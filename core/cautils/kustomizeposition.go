package cautils

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/kubescape/k8s-interface/workloadinterface"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

// KustomizePosition is where a rendered resource is in the file Kustomize read
// it from. A namePrefix or nameSuffix renames resources, so the rendered name
// may not be in that file, or may be the name of another resource there.
type KustomizePosition struct {
	WorkloadDocument
	// Kind and Name are the resource's in the file, before Kustomize renamed
	// it. They tell whether the file still has it at this position.
	Kind string
	Name string
}

// unknownKustomizePosition is the position of a resource that may have been
// renamed and can't be traced. Its rendered name must not be looked up.
var unknownKustomizePosition = KustomizePosition{WorkloadDocument: WorkloadDocument{Document: -1}}

// Known reports whether the position could be determined.
func (p KustomizePosition) Known() bool { return p.Document >= 0 }

// newPositionKey returns the annotation that carries a resource's position
// through a build. It is random, so no scanned file can hold or select it. It
// is a variable so a test can make them collide.
var newPositionKey = func() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return "internal.kubescape.io/position-" + hex.EncodeToString(id[:])
}

type positionMark struct {
	file     string
	position KustomizePosition
}

// positionFileSystem adds an annotation with its position to each resource of
// the given files as Kustomize reads them. The files on disk don't change.
type positionFileSystem struct {
	filesys.FileSystem
	key   string
	files map[string]struct{}
	// marks are the positions given out. An annotation holds an index into it.
	marks []positionMark
	// collision is set when a file that was read already has the key.
	collision bool
}

func (fs *positionFileSystem) ReadFile(path string) ([]byte, error) {
	data, err := fs.FileSystem.ReadFile(path)
	if err != nil {
		return data, err
	}
	if bytes.Contains(data, []byte(fs.key)) {
		fs.collision = true
		return data, nil
	}
	if _, ok := fs.files[path]; !ok {
		return data, nil
	}
	return fs.mark(path, data), nil
}

// mark returns data with every resource annotated, or data itself when it can't
// be read, in which case Kustomize reports the error or the resources have no
// known position. Documents are numbered as WorkloadDocuments numbers them.
func (fs *positionFileSystem) mark(path string, data []byte) []byte {
	var marked bytes.Buffer
	encoder := kyaml.NewEncoder(&marked)
	decoder := kyaml.NewDecoder(bytes.NewReader(data))
	for i := 0; ; i++ {
		var document kyaml.Node
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return data
		}
		node := kyaml.NewRNode(&document)
		if node.IsNilOrEmpty() {
			continue
		}
		// Kustomize expands anchors too. Doing it first keeps a mark from being
		// shared by two resources that share their metadata.
		if err := node.DeAnchor(); err != nil {
			return data
		}
		fs.markResource(path, node.YNode(), i, nil)
		if err := encoder.Encode(node.YNode()); err != nil {
			return data
		}
	}
	if err := encoder.Close(); err != nil {
		return data
	}
	return marked.Bytes()
}

func (fs *positionFileSystem) markResource(path string, node *kyaml.Node, document int, items []int) {
	kind := mappingEntry(node, "kind")
	if kind == nil {
		return
	}
	// Kustomize replaces a List by its items, however deep.
	if list := mappingEntry(node, "items"); strings.HasSuffix(kind.Value, "List") && list != nil {
		if list.Kind == kyaml.SequenceNode {
			for i, item := range list.Content {
				fs.markResource(path, item, document, append(slices.Clone(items), i))
			}
		}
		return
	}
	metadata := mappingEntry(node, "metadata")
	name := mappingEntry(metadata, "name")
	if name == nil {
		return
	}
	annotations := &kyaml.Node{Kind: kyaml.MappingNode, Tag: kyaml.NodeTagMap}
	if old := mappingEntry(metadata, "annotations"); old != nil && old.Kind == kyaml.MappingNode {
		annotations = withEntry(old, "", nil)
	} else if old != nil && old.Tag != kyaml.NodeTagNull {
		return
	}
	fs.marks = append(fs.marks, positionMark{file: path, position: KustomizePosition{
		WorkloadDocument: WorkloadDocument{Document: document, Items: items},
		Kind:             kind.Value,
		Name:             name.Value,
	}})
	annotations = withEntry(annotations, fs.key, &kyaml.Node{Kind: kyaml.ScalarNode, Tag: kyaml.NodeTagString, Style: kyaml.DoubleQuotedStyle, Value: strconv.Itoa(len(fs.marks) - 1)})
	*node = *withEntry(node, "metadata", withEntry(metadata, "annotations", annotations))
}

func mappingEntry(mapping *kyaml.Node, key string) *kyaml.Node {
	if mapping == nil || mapping.Kind != kyaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// withEntry returns a copy of mapping with key set to value, or a plain copy
// when value is nil. The original may be shared and is left as it is.
func withEntry(mapping *kyaml.Node, key string, value *kyaml.Node) *kyaml.Node {
	copied := *mapping
	copied.Content = slices.Clone(mapping.Content)
	if value == nil {
		return &copied
	}
	for i := 0; i+1 < len(copied.Content); i += 2 {
		if copied.Content[i].Value == key {
			copied.Content[i+1] = value
			return &copied
		}
	}
	copied.Content = append(copied.Content, &kyaml.Node{Kind: kyaml.ScalarNode, Tag: kyaml.NodeTagString, Value: key}, value)
	return &copied
}

// take removes the annotation from obj and returns the mark it names.
func (fs *positionFileSystem) take(obj map[string]any) (positionMark, bool) {
	metadata, _ := obj["metadata"].(map[string]any)
	annotations, _ := metadata["annotations"].(map[string]any)
	value, ok := annotations[fs.key].(string)
	if !ok {
		return positionMark{}, false
	}
	delete(annotations, fs.key)
	if len(annotations) == 0 {
		delete(metadata, "annotations")
	}
	i, err := strconv.Atoi(value)
	if err != nil || i < 0 || i >= len(fs.marks) {
		return positionMark{}, false
	}
	return fs.marks[i], true
}

// markedOrigins is originFilesFor for a kustomization that renames resources:
// it also returns each resource's position in its file. It reports false unless
// the marked build, without the marks, is the same as the plain build resource
// for resource. The marked build is used for the files and positions only.
func markedOrigins(newKustomizer func() *krusty.Kustomizer, directory string, plan originPlan, plain []workloadinterface.IMetadata, allowRemote bool) ([]string, []KustomizePosition, bool) {
	marks := &positionFileSystem{key: newPositionKey(), files: plan.renamed}
	var rendered []byte
	base, ok := directory, false
	if plan.mode == originWrapper {
		rendered, base, ok = renderWrapped(newKustomizer, directory, plan.preserved, allowRemote, marks)
	} else {
		rendered, ok = renderMarked(newKustomizer, directory, allowRemote, marks)
	}
	if !ok || marks.collision {
		return nil, nil, false
	}
	annotated, err := ReadFile(rendered, YAML_FILE_FORMAT)
	if (err != nil && !OnlySkippedEntries(err)) || len(annotated) != len(plain) {
		return nil, nil, false
	}
	files := make([]string, len(annotated))
	positions := make([]KustomizePosition, len(annotated))
	for i := range annotated {
		mark, marked := marks.take(annotated[i].GetObject())
		files[i] = plan.originFile(annotated[i].GetObject(), base, plan.mode == originWrapper)
		if !reflect.DeepEqual(annotated[i].GetObject(), plain[i].GetObject()) {
			return nil, nil, false
		}
		positions[i] = unknownKustomizePosition
		if marked && files[i] != "" && isSameFile(files[i], mark.file) {
			positions[i] = mark.position
		}
	}
	return files, positions, true
}

func renderMarked(newKustomizer func() *krusty.Kustomizer, directory string, allowRemote bool, marks *positionFileSystem) ([]byte, bool) {
	fSys := &kustomizeHelmFileSystem{FileSystem: &boundedOnDiskFileSystem{FileSystem: filesys.MakeFsOnDisk()}, allowRemote: allowRemote}
	var disk filesys.FileSystem = fSys
	if marks != nil {
		marks.FileSystem = fSys
		disk = marks
	}
	resMap, err := newKustomizer().Run(disk, directory)
	if err != nil || fSys.recordedValidationErr() != nil {
		return nil, false
	}
	yml, err := resMap.AsYaml()
	return yml, err == nil
}

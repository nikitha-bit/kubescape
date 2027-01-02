package cautils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// positionCM is a ConfigMap whose data.id says which one it is, whatever
// Kustomize renames it to.
func positionCM(name, id string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\ndata:\n  id: %s\n", name, id)
}

func positionItem(name, id string) string {
	return "- " + strings.TrimSpace(strings.ReplaceAll(positionCM(name, id), "\n", "\n  ")) + "\n"
}

// rawID returns data.id, or the name when there is none, of the resource at position in file.
func rawID(t *testing.T, file string, position KustomizePosition) string {
	t.Helper()
	return positionID(rawAt(t, file, position))
}

func rawAt(t *testing.T, file string, position KustomizePosition) map[string]any {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var value any
	for i := 0; i <= position.Document; i++ {
		value = nil
		require.NoError(t, decoder.Decode(&value))
	}
	for _, item := range position.Items {
		value = value.(map[string]any)["items"].([]any)[item]
	}
	return value.(map[string]any)
}

func positionID(obj map[string]any) string {
	if data, ok := obj["data"].(map[string]any); ok && data["id"] != nil {
		return fmt.Sprint(data["id"])
	}
	return "kind " + obj["kind"].(string)
}

func TestKustomizePositions(t *testing.T) {
	const own = "buildMetadata: [originAnnotations]\n"
	tests := []struct {
		name  string
		files map[string]string
		// want maps each rendered name to its position as file:document[items],
		// "unknown" when it must not be located, or "" when it is not tracked.
		want map[string]string
	}{
		{"the rendered name is another resource's", map[string]string{
			"base/kustomization.yaml": "resources: [a.yaml]\n", "base/a.yaml": positionCM("web", "id1") + "---\n" + positionCM("dev-web", "id2"),
			"overlay/kustomization.yaml": "resources: [../base]\nnamePrefix: dev-\n",
		}, map[string]string{"dev-web": "a.yaml:0[]", "dev-dev-web": "a.yaml:1[]"}},
		{"its own buildMetadata", map[string]string{
			"base/kustomization.yaml": "resources: [a.yaml]\n", "base/a.yaml": positionCM("web", "id1") + "---\n" + positionCM("dev-web", "id2"),
			"overlay/kustomization.yaml": own + "resources: [../base]\nnamePrefix: dev-\n",
		}, map[string]string{"dev-web": "a.yaml:0[]", "dev-dev-web": "a.yaml:1[]"}},
		{"managedByLabel", map[string]string{
			"base/kustomization.yaml": "resources: [a.yaml]\n", "base/a.yaml": positionCM("web", "id1"),
			"overlay/kustomization.yaml": "buildMetadata: [managedByLabel]\nresources: [../base]\nnamePrefix: dev-\n",
		}, map[string]string{"dev-web": "a.yaml:0[]"}},
		{"stacked", map[string]string{
			"base/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: a-\nnameSuffix: -z\n", "base/a.yaml": positionCM("x", "id1") + "---\n" + positionCM("a-x-z", "id2"),
			"mid/kustomization.yaml":     "resources: [../base]\nnameSuffix: -y\n",
			"overlay/kustomization.yaml": "resources: [../mid]\nnamePrefix: b-\nnamespace: ns\n",
		}, map[string]string{"b-a-x-z-y": "a.yaml:0[]", "b-a-a-x-z-z-y": "a.yaml:1[]"}},
		{"kinds that keep their name", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: ns\n---\n" + positionCM("ns", "id1") +
				"---\napiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: foos.x.io\nspec: {group: x.io}\n" +
				"---\napiVersion: apiregistration.k8s.io/v1\nkind: APIService\nmetadata:\n  name: v1.x.io\nspec: {group: x.io}\n",
		}, map[string]string{"ns": "a.yaml:0[]", "dev-ns": "a.yaml:1[]", "foos.x.io": "a.yaml:2[]", "v1.x.io": "a.yaml:3[]"}},
		{"empty and comment-only documents", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml":             "# comment\n---\n# another\n---\n" + positionCM("web", "id1") + "---\n---\n" + positionCM("dev-web", "id2"),
		}, map[string]string{"dev-web": "a.yaml:1[]", "dev-dev-web": "a.yaml:3[]"}},
		{"CRLF", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml":             strings.ReplaceAll(positionCM("web", "id1")+"---\n"+positionCM("dev-web", "id2"), "\n", "\r\n"),
		}, map[string]string{"dev-web": "a.yaml:0[]", "dev-dev-web": "a.yaml:1[]"}},
		{"JSON", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.json]\nnamePrefix: dev-\n",
			"overlay/a.json":             `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"web"},"data":{"id":"id1"}}`,
		}, map[string]string{"dev-web": "a.json:0[]"}},
		{"a List", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml":             "apiVersion: v1\nkind: List\nitems:\n" + positionItem("web", "id1") + positionItem("dev-web", "id2"),
		}, map[string]string{"dev-web": "a.yaml:0[0]", "dev-dev-web": "a.yaml:0[1]"}},
		{"a typed List after a document, and a nested one", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml": positionCM("w", "id0") + "---\napiVersion: v1\nkind: ConfigMapList\nitems:\n" + positionItem("web", "id1") + positionItem("dev-web", "id2") +
				"---\n{apiVersion: v1, kind: List, items: [{apiVersion: v1, kind: List, items: [{apiVersion: v1, kind: ConfigMap, metadata: {name: deep}, data: {id: 'id3'}}]}]}\n",
		}, map[string]string{"dev-w": "a.yaml:0[]", "dev-web": "a.yaml:1[0]", "dev-dev-web": "a.yaml:1[1]", "dev-deep": "a.yaml:2[0 0]"}},
		{"anchors shared by two items", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml": "apiVersion: v1\nkind: List\nitems:\n- &one\n  apiVersion: v1\n  kind: ConfigMap\n  metadata: &m\n    name: web\n    annotations: &a {x: y}\n  data: {id: 'id1'}\n" +
				"- <<: *one\n  metadata:\n    <<: *m\n    name: dev-web\n  data: {id: 'id2'}\n",
		}, map[string]string{"dev-web": "a.yaml:0[0]", "dev-dev-web": "a.yaml:0[1]"}},
		{"patches", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\npatches:\n- path: p.yaml\n- target: {kind: Deployment}\n  patch: |-\n    - op: replace\n      path: /spec/replicas\n      value: 3\n",
			"overlay/a.yaml":             "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 1\n",
			"overlay/p.yaml":             "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  paused: true\n",
		}, map[string]string{"dev-web": "a.yaml:0[]"}},
		// The marks of a patch would end up on what it patches.
		{"a resource file that is also a patch", map[string]string{
			"overlay/kustomization.yaml":      "resources: [base]\npatches:\n- path: base/p.yaml\nnameSuffix: -s\n",
			"overlay/base/kustomization.yaml": "resources: [a.yaml, p.yaml]\nnamePrefix: dev-\n",
			"overlay/base/a.yaml":             "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 1\n",
			"overlay/base/p.yaml":             "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: other\nspec:\n  paused: true\n",
		}, map[string]string{"dev-web-s": "a.yaml:0[]", "dev-other-s": "unknown"}},
		{"replacements", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\nreplacements:\n- source: {kind: ConfigMap, name: web, fieldPath: data.id}\n  targets:\n  - select: {kind: ConfigMap, name: web}\n    fieldPaths: [data.copy]\n    options: {create: true}\n",
			"overlay/a.yaml":             positionCM("web", "id1"),
		}, map[string]string{"dev-web": ""}},
		{"a component", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\ncomponents: [../c]\nnameSuffix: -s\n",
			"overlay/a.yaml":             positionCM("web", "id1") + "---\n" + positionCM("c-web", "id2"),
			"c/kustomization.yaml":       "apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\nresources: [b.yaml]\nnamePrefix: c-\n",
			"c/b.yaml":                   positionCM("extra", "id3"),
		}, map[string]string{"c-web-s": "a.yaml:0[]", "c-c-web-s": "a.yaml:1[]", "c-extra-s": "b.yaml:0[]"}},
		{"generators", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\nconfigMapGenerator:\n- name: gen\n  literals: [id=id9]\nsecretGenerator:\n- name: sec\n  literals: [id=id8]\ngeneratorOptions: {disableNameSuffixHash: true}\n",
			"overlay/a.yaml":             positionCM("web", "id1"),
		}, map[string]string{"dev-web": "a.yaml:0[]", "dev-gen": "unknown", "dev-sec": "unknown"}},
		{"a manifest that is also a generator's input", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\nconfigMapGenerator:\n- name: gen\n  files: [a.yaml]\ngeneratorOptions: {disableNameSuffixHash: true}\n",
			"overlay/a.yaml":             positionCM("web", "id1"),
		}, map[string]string{"dev-web": "unknown", "dev-gen": "unknown"}},
		{"one base twice", map[string]string{
			"base/kustomization.yaml": "resources: [a.yaml]\n", "base/a.yaml": positionCM("web", "id1") + "---\n" + positionCM("b-web", "id2"),
			"a/kustomization.yaml":       "resources: [../base]\nnamePrefix: a-\n",
			"b/kustomization.yaml":       "resources: [../base]\nnamePrefix: b-\n",
			"overlay/kustomization.yaml": "resources: [../a, ../b]\n",
		}, map[string]string{"a-web": "a.yaml:0[]", "a-b-web": "a.yaml:1[]", "b-web": "a.yaml:0[]", "b-b-web": "a.yaml:1[]"}},
		{"nothing is renamed", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamespace: ns\n", "overlay/a.yaml": positionCM("web", "id1"),
		}, map[string]string{"web": ""}},
		// A bundle entry that can't be read is skipped, and the rest is scanned.
		// The Deployment that the bundle installs is not in the file as such.
		{"a skipped entry of an operator bundle", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n",
			"overlay/a.yaml": positionCM("web", "id1") + "---\n" + positionCM("dev-web", "id2") +
				"---\n{apiVersion: operators.coreos.com/v1alpha1, kind: ClusterServiceVersion, metadata: {name: op}, spec: {install: {strategy: deployment, spec: {deployments: [{name: op-web, spec: {replicas: 1}}, {spec: {replicas: 1}}]}}}}\n",
		}, map[string]string{"dev-web": "a.yaml:0[]", "dev-dev-web": "a.yaml:1[]", "dev-op": "a.yaml:2[]", "op-web": "unknown"}},
		{"existing annotations", map[string]string{
			"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\ncommonAnnotations: {team: x}\n",
			"overlay/a.yaml": strings.Replace(positionCM("web", "id1"), "  name", "  annotations: {k: 'yes'}\n  name", 1) + "---\n" +
				strings.Replace(positionCM("web2", "id2"), "  name", "  annotations:\n  name", 1) + "---\n" + strings.Replace(positionCM("web3", "id3"), "  name", "  annotations: {}\n  name", 1),
		}, map[string]string{"dev-web": "a.yaml:0[]", "dev-web2": "a.yaml:1[]", "dev-web3": "a.yaml:2[]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kd, got, ids := renderPositions(t, tt.files)
			assert.Equal(t, tt.want, got)
			for id, position := range kd.positions {
				if position.Known() {
					if want := ids[id]; !strings.HasPrefix(want, "kind ") {
						assert.Equal(t, want, rawID(t, kd.origins[id], position), id)
					}
				}
			}
		})
	}
}

// renderPositions renders files' overlay directory and describes each position.
func renderPositions(t *testing.T, files map[string]string) (*KustomizeDirectory, map[string]string, map[string]string) {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	dir := filepath.Join(root, "overlay")
	kd := NewKustomizeDirectory(dir)
	workloads, errs := kd.GetWorkloads(dir)
	_, errs = takeSkippedEntries(errs)
	require.Empty(t, errs)
	got, ids := map[string]string{}, map[string]string{}
	for _, workload := range workloads[lexicalAbsPath(dir)] {
		raw, err := json.Marshal(workload.GetObject())
		require.NoError(t, err)
		assert.NotContains(t, string(raw)+workload.GetID(), "kubescape.io/position-")
		ids[workload.GetID()] = positionID(workload.GetObject())
		position, tracked := kd.positions[workload.GetID()]
		switch {
		case !tracked:
			got[workload.GetName()] = ""
		case !position.Known():
			got[workload.GetName()] = "unknown"
		default:
			got[workload.GetName()] = fmt.Sprintf("%s:%d%v", filepath.Base(kd.origins[workload.GetID()]), position.Document, position.Items)
		}
	}
	return kd, got, ids
}

// A scanned file that has the marker's key makes the marked build useless. The
// annotation is the user's and stays, and nothing is located.
func TestKustomizePositionKeyCollision(t *testing.T) {
	original := newPositionKey
	t.Cleanup(func() { newPositionKey = original })
	newPositionKey = func() string { return "example.com/taken" }
	annotated := strings.Replace(positionCM("web", "id1"), "  name", "  annotations: {example.com/taken: '1'}\n  name", 1)
	for name, files := range map[string]map[string]string{
		"resource":          {"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\n", "overlay/a.yaml": annotated + "---\n" + positionCM("dev-web", "id2")},
		"commonAnnotations": {"overlay/kustomization.yaml": "resources: [a.yaml]\nnamePrefix: dev-\ncommonAnnotations: {example.com/taken: '1'}\n", "overlay/a.yaml": positionCM("web", "id1") + "---\n" + positionCM("dev-web", "id2")},
	} {
		t.Run(name, func(t *testing.T) {
			kd, got, _ := renderPositions(t, files)
			assert.Equal(t, map[string]string{"dev-web": "unknown", "dev-dev-web": "unknown"}, got)
			assert.Len(t, kd.origins, 2, "the files are still known")
			workloads, _ := kd.GetWorkloads(kd.path)
			found := false
			for _, list := range workloads {
				for _, workload := range list {
					found = found || annotationsOf(workload)["example.com/taken"] == "1"
				}
			}
			assert.True(t, found, "the user's annotation stays")
		})
	}
}

// Kustomize refuses a resource that only has a generateName. Marking the
// others must not change that, nor show in the error.
func TestKustomizePositionsWithAGenerateName(t *testing.T) {
	dir := t.TempDir()
	job := "apiVersion: batch/v1\nkind: Job\nmetadata:\n  generateName: migrate-\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yaml"), []byte(positionCM("web", "id1")+"---\n"+job), 0o600))
	for _, prefix := range []string{"", "namePrefix: dev-\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte("resources: [a.yaml]\n"+prefix), 0o600))
		kd := NewKustomizeDirectory(dir)
		_, errs := kd.GetWorkloads(dir)
		require.Len(t, errs, 1)
		assert.ErrorContains(t, errs[0], "missing metadata.name")
		assert.NotContains(t, errs[0].Error(), "kubescape.io/position-")
		assert.Empty(t, kd.positions)
	}
}

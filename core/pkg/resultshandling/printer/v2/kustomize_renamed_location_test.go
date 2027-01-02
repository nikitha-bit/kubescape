package printer

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/armosec/armoapi-go/armotypes"
	"github.com/go-git/go-git/v5"
	"github.com/kubescape/kubescape/v4/core/cautils"
	"github.com/kubescape/kubescape/v4/core/pkg/resourcehandler"
	"github.com/kubescape/kubescape/v4/core/pkg/resultshandling/pathparse"
	"github.com/kubescape/opa-utils/reporthandling"
	"github.com/kubescape/opa-utils/reporthandling/results/v1/resourcesresults"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// renamedDeployments returns a manifest with a privileged Deployment for each
// name. Its image is id:<file>-<name>, which tells whose it is after a rename.
func renamedDeployments(file string, names ...string) string {
	documents := make([]string, len(names))
	for i, name := range names {
		documents[i] = fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      containers:
      - name: c
        image: id:%s-%s
        securityContext:
          privileged: true
`, name, file, name)
	}
	return strings.Join(documents, "---\n")
}

// renamedList is renamedDeployments as items of one List.
func renamedList(file string, names ...string) string {
	list := "apiVersion: v1\nkind: List\nitems:\n"
	for _, name := range names {
		list += "- " + strings.ReplaceAll(strings.TrimSpace(renamedDeployments(file, name)), "\n", "\n  ") + "\n"
	}
	return list
}

// issue7872Manifest is the base file of issue 7872: web is privileged on line
// 16, and dev-web, the name a dev- prefix gives web, on line 33.
const issue7872Manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  selector:
    matchLabels: {app: web}
  template:
    metadata:
      labels: {app: web}
    spec:
      containers:
      - name: c
        image: nginx:1.27
        securityContext:
          privileged: true
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: dev-web
spec:
  selector:
    matchLabels: {app: dev-web}
  template:
    metadata:
      labels: {app: dev-web}
    spec:
      containers:
      - name: c
        image: nginx:1.27
        securityContext:
          privileged: true
`

// renamedLines loads the inputs below files' root as a file scan does. For each
// rendered Deployment, as "<name> <image>", it returns the file and line that
// SARIF, GitLab and GitHub Actions report for privileged. The line is 1, and
// absent from the terminal evidence, when it is not known.
func renamedLines(t *testing.T, files map[string]string, inputs ...string) map[string]string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	// The origin file is reported only inside the scan root, a repository here.
	_, err := git.PlainInit(root, false)
	require.NoError(t, err)
	info := &cautils.ScanInfo{}
	for _, input := range inputs {
		info.InputPatterns = append(info.InputPatterns, filepath.Join(root, input))
	}
	match := reporthandling.RuleMatchObjects{APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"}}
	framework := reporthandling.Framework{Controls: []reporthandling.Control{{Rules: []reporthandling.PolicyRule{{Match: []reporthandling.RuleMatchObjects{match}}}}}}
	session := cautils.NewOPASessionObj(context.Background(), []reporthandling.Framework{framework}, nil, info, nil)
	_, resources, _, _, err := resourcehandler.NewFileResourceHandler().GetResources(context.Background(), session, info)
	require.NoError(t, err)
	session.AllResources = resources

	control := &resourcesresults.ResourceAssociatedControl{
		ControlID: "C-0057",
		ResourceAssociatedRules: []resourcesresults.ResourceAssociatedRule{{
			Paths: []armotypes.PosturePaths{{DeletePath: privilegedPath}},
		}},
	}
	got := map[string]string{}
	for id, resource := range resources {
		source := session.ResourceSource[id]
		path := filepath.Join(source.Path, source.RelativePath)
		resolver := newFixReportCache().locationResolver(path, "SARIF")
		require.NotNil(t, resolver, "%s has no origin file: %s", id, path)
		line := resolveFixLocation(session, resolver, control, id).Line

		evidence, known := 1, false
		if locate := originFileLocator(session, resolver, id); locate != nil {
			if location, ok := locate(privilegedPath); ok {
				evidence, known = location.Line, true
			}
		}
		assert.Equal(t, evidence, line, id)
		assert.Equal(t, known, line != 1, id)

		image, _ := getPathValue(normalizeForPathExtraction(resource.GetObject()), mustSegments(t, "spec.template.spec.containers[0].image"))
		got[fmt.Sprintf("%s %v", resource.GetName(), image)] = fmt.Sprintf("%s:%d", filepath.Base(path), line)
	}
	return got
}

// A namePrefix or nameSuffix of each overlay in a stack renames a resource
// again. Its finding is on its own line in the base file, whatever other
// resource has the rendered name, or a name on the way to it, in that file.
// In a renamedDeployments file, privileged is on line 12, 25 and 38 of the
// documents in order.
func TestKustomizeStackedRenamesKeepTheirOwnLine(t *testing.T) {
	overlay := func(base, options string) string { return "resources: [" + base + "]\n" + options }
	tests := []struct {
		name   string
		files  map[string]string
		inputs []string
		want   map[string]string
	}{
		{
			name: "one prefix, the example of issue 7872",
			files: map[string]string{
				"base/kustomization.yaml": overlay("deploy.yaml", ""), "base/deploy.yaml": issue7872Manifest,
				"top/kustomization.yaml": overlay("../base", "namePrefix: dev-\n"),
			},
			want: map[string]string{"dev-web nginx:1.27": "deploy.yaml:16", "dev-dev-web nginx:1.27": "deploy.yaml:33"},
		},
		{
			name: "one suffix",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "web-dev"),
				"top/kustomization.yaml": overlay("../base", "nameSuffix: -dev\n"),
			},
			want: map[string]string{"web-dev id:a-web": "a.yaml:12", "web-dev-dev id:a-web-dev": "a.yaml:25"},
		},
		{
			name: "a prefix and a suffix in one overlay",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "dev-web-x"),
				"top/kustomization.yaml": overlay("../base", "namePrefix: dev-\nnameSuffix: -x\n"),
			},
			want: map[string]string{"dev-web-x id:a-web": "a.yaml:12", "dev-dev-web-x-x id:a-dev-web-x": "a.yaml:25"},
		},
		{
			name: "items of a List after another document",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "first") + "---\n" + renamedList("a", "web", "dev-web"),
				"top/kustomization.yaml": overlay("../base", "namePrefix: dev-\n"),
			},
			want: map[string]string{"dev-first id:a-first": "a.yaml:12", "dev-web id:a-web": "a.yaml:28", "dev-dev-web id:a-dev-web": "a.yaml:40"},
		},
		{
			name: "a namespace as well",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "dev-web"),
				"top/kustomization.yaml": overlay("../base", "namePrefix: dev-\nnamespace: prod\n"),
			},
			want: map[string]string{"dev-web id:a-web": "a.yaml:12", "dev-dev-web id:a-dev-web": "a.yaml:25"},
		},
		{
			name: "two prefixes",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "a-web", "b-a-web"),
				"mid/kustomization.yaml": overlay("../base", "namePrefix: a-\n"),
				"top/kustomization.yaml": overlay("../mid", "namePrefix: b-\n"),
			},
			want: map[string]string{"b-a-web id:a-web": "a.yaml:12", "b-a-a-web id:a-a-web": "a.yaml:25", "b-a-b-a-web id:a-b-a-web": "a.yaml:38"},
		},
		{
			name: "two prefixes, the other resource first",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "b-a-web", "a-web", "web"),
				"mid/kustomization.yaml": overlay("../base", "namePrefix: a-\n"),
				"top/kustomization.yaml": overlay("../mid", "namePrefix: b-\n"),
			},
			want: map[string]string{"b-a-b-a-web id:a-b-a-web": "a.yaml:12", "b-a-a-web id:a-a-web": "a.yaml:25", "b-a-web id:a-web": "a.yaml:38"},
		},
		{
			name: "three prefixes",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "b-a-web", "c-b-a-web"),
				"one/kustomization.yaml": overlay("../base", "namePrefix: a-\n"),
				"two/kustomization.yaml": overlay("../one", "namePrefix: b-\n"),
				"top/kustomization.yaml": overlay("../two", "namePrefix: c-\n"),
			},
			want: map[string]string{"c-b-a-web id:a-web": "a.yaml:12", "c-b-a-b-a-web id:a-b-a-web": "a.yaml:25", "c-b-a-c-b-a-web id:a-c-b-a-web": "a.yaml:38"},
		},
		{
			name: "two suffixes",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "web-x", "web-x-y"),
				"mid/kustomization.yaml": overlay("../base", "nameSuffix: -x\n"),
				"top/kustomization.yaml": overlay("../mid", "nameSuffix: -y\n"),
			},
			want: map[string]string{"web-x-y id:a-web": "a.yaml:12", "web-x-x-y id:a-web-x": "a.yaml:25", "web-x-y-x-y id:a-web-x-y": "a.yaml:38"},
		},
		{
			name: "a prefix and a suffix in each of two overlays",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "a-web-x", "b-a-web-x-y"),
				"mid/kustomization.yaml": overlay("../base", "namePrefix: a-\nnameSuffix: -x\n"),
				"top/kustomization.yaml": overlay("../mid", "namePrefix: b-\nnameSuffix: -y\n"),
			},
			want: map[string]string{"b-a-web-x-y id:a-web": "a.yaml:12", "b-a-a-web-x-x-y id:a-a-web-x": "a.yaml:25", "b-a-b-a-web-x-y-x-y id:a-b-a-web-x-y": "a.yaml:38"},
		},
		{
			name: "a prefix in one overlay and a suffix in the next",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "a-web", "a-web-y"),
				"mid/kustomization.yaml": overlay("../base", "namePrefix: a-\n"),
				"top/kustomization.yaml": overlay("../mid", "nameSuffix: -y\n"),
			},
			want: map[string]string{"a-web-y id:a-web": "a.yaml:12", "a-a-web-y id:a-a-web": "a.yaml:25", "a-a-web-y-y id:a-a-web-y": "a.yaml:38"},
		},
		{
			name: "the resource with the rendered name is in another file, added on the way",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web"),
				"mid/kustomization.yaml": overlay("../base, b.yaml", "namePrefix: a-\n"), "mid/b.yaml": renamedDeployments("b", "other", "b-a-web"),
				"top/kustomization.yaml": overlay("../mid", "namePrefix: b-\n"),
			},
			want: map[string]string{"b-a-web id:a-web": "a.yaml:12", "b-a-other id:b-other": "b.yaml:12", "b-a-b-a-web id:b-b-a-web": "b.yaml:25"},
		},
		{
			// The file is also a patch, so its resources have no known position.
			name: "uncertain, and another resource has the rendered name",
			files: map[string]string{
				"mid/base/kustomization.yaml": overlay("a.yaml", ""), "mid/base/a.yaml": renamedDeployments("a", "web", "b-a-web"),
				"mid/kustomization.yaml": overlay("base", "namePrefix: a-\npatches:\n- path: base/a.yaml\n"),
				"top/kustomization.yaml": overlay("../mid", "namePrefix: b-\n"),
			},
			want: map[string]string{"b-a-web id:a-web": "a.yaml:1", "b-a-b-a-web id:a-b-a-web": "a.yaml:1"},
		},
		{
			name: "one base in two overlays",
			files: map[string]string{
				"base/kustomization.yaml": overlay("a.yaml", ""), "base/a.yaml": renamedDeployments("a", "web", "a-web", "b-web"),
				"a/kustomization.yaml": overlay("../base", "namePrefix: a-\n"),
				"b/kustomization.yaml": overlay("../base", "namePrefix: b-\n"),
			},
			inputs: []string{"a", "b"},
			want: map[string]string{
				"a-web id:a-web": "a.yaml:12", "a-a-web id:a-a-web": "a.yaml:25", "a-b-web id:a-b-web": "a.yaml:38",
				"b-web id:a-web": "a.yaml:12", "b-a-web id:a-a-web": "a.yaml:25", "b-b-web id:a-b-web": "a.yaml:38",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.inputs == nil {
				tt.inputs = []string{"top"}
			}
			assert.Equal(t, tt.want, renamedLines(t, tt.files, tt.inputs...))
		})
	}
}

// Two overlays of one base can give two of its resources the same name: a-b-
// and web, and a- and b-web. Both are kept, each with its own line.
func TestKustomizeOverlaysThatRenderTheSameName(t *testing.T) {
	files := map[string]string{
		"base/kustomization.yaml": "resources: [a.yaml]\n", "base/a.yaml": renamedDeployments("a", "web", "b-web"),
		"ab/kustomization.yaml": "resources: [../base]\nnamePrefix: a-b-\n",
		"a/kustomization.yaml":  "resources: [../base]\nnamePrefix: a-\n",
	}
	want := map[string]string{
		"a-b-web id:a-web": "a.yaml:12", "a-b-b-web id:a-b-web": "a.yaml:25",
		"a-web id:a-web": "a.yaml:12", "a-b-web id:a-b-web": "a.yaml:25",
	}
	for name, inputs := range map[string][]string{"two inputs": {"ab", "a"}, "two inputs, reversed": {"a", "ab"}} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, renamedLines(t, files, inputs...))
		})
	}
	t.Run("their parent directory, with the base", func(t *testing.T) {
		all := maps.Clone(want)
		all["web id:a-web"], all["b-web id:a-b-web"] = "a.yaml:12", "a.yaml:25"
		assert.Equal(t, all, renamedLines(t, files, "."))
	})
}

func mustSegments(t *testing.T, path string) []pathparse.Segment {
	t.Helper()
	segments, err := pathparse.ParsePath(path)
	require.NoError(t, err)
	return segments
}

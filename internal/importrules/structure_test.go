package importrules

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func goModRequireLines(data []byte) []int {
	var lines []int
	for i, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "require" || strings.HasPrefix(fields[0], "require(") {
			lines = append(lines, i+1)
		}
	}
	return lines
}

func TestRootGoModHasNoRequires(t *testing.T) {
	path := filepath.Join("..", "..", "go.mod")
	data, err := os.ReadFile(path) //nolint:gosec // G304: fixed repository path
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	for _, n := range goModRequireLines(data) {
		t.Errorf("go.mod:%d: root module must stay stdlib-only: %s", n, strings.TrimSpace(lines[n-1]))
	}
}

func TestRootGoModRequireDetection(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []int
	}{
		{name: "none", src: "module x\n\ngo 1.24.0\n", want: nil},
		{name: "inline", src: "module x\nrequire example.com/a v1.0.0\n", want: []int{2}},
		{name: "block", src: "module x\n\nrequire (\n\texample.com/a v1.0.0\n)\n", want: []int{3}},
		{name: "compact block", src: "module x\nrequire(example.com/a v1.0.0)\n", want: []int{2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := goModRequireLines([]byte(tc.src)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("goModRequireLines = %v, want %v", got, tc.want)
			}
		})
	}
}

// pluginModuleViolations returns every Go file under plugins/ that is outside a
// plugin module. A plugin module must be exactly plugins/<kind>/<name>.
func pluginModuleViolations(root string) ([]string, error) {
	plugins := filepath.Join(root, "plugins")
	var out []string
	err := filepath.WalkDir(plugins, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		dir := filepath.Dir(path)
		for {
			if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
				return nil
			}
			if filepath.Clean(dir) == filepath.Clean(plugins) {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func TestPluginDirectoriesHaveOwnGoMod(t *testing.T) {
	root := filepath.Join("..", "..")
	violations, err := pluginModuleViolations(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range violations {
		t.Errorf("%s contains Go files but no plugins/<kind>/<name>/go.mod module", rel)
	}
}

func TestPluginModulesHaveCanonicalLayout(t *testing.T) {
	root := filepath.Join("..", "..")
	plugins := filepath.Join(root, "plugins")
	err := filepath.WalkDir(plugins, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if _, statErr := os.Stat(filepath.Join(path, "go.mod")); statErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		parts := strings.Split(rel, "/")
		if len(parts) != 3 || parts[0] != "plugins" || parts[1] == "" || parts[2] == "" {
			t.Errorf("%s: plugin module must live at plugins/<kind>/<name>", rel)
			return nil
		}
		if _, statErr := os.Stat(filepath.Join(path, "README.md")); statErr != nil {
			t.Errorf("%s: plugin module needs README.md", rel)
		}
		if !moduleHasConformanceTest(path) {
			t.Errorf("%s: plugin module needs a *_test.go importing testkit/contract", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moduleHasConformanceTest(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // G304: fixed module directory
		if readErr == nil && strings.Contains(string(data), "testkit/contract") {
			return true
		}
	}
	return false
}

func TestPluginModuleRuleFixtures(t *testing.T) {
	write := func(t *testing.T, root, rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name: "nested subpackage of a plugin module",
			files: map[string]string{
				"plugins/model/replay/go.mod":                "module example.com/replay\n\ngo 1.24.0\n",
				"plugins/model/replay/replay.go":             "package replay\n",
				"plugins/model/replay/internal/helper/x.go":  "package helper\n",
				"plugins/model/replay/internal/helper/x2.go": "package helper\n",
			},
			want: nil,
		},
		{
			name: "legacy-style plugin without module",
			files: map[string]string{
				"plugins/langfuse/langfuse.go": "package langfuse\n",
			},
			want: []string{"plugins/langfuse/langfuse.go"},
		},
		{
			name: "new plugin without go.mod",
			files: map[string]string{
				"plugins/newplugin/main.go": "package newplugin\n",
			},
			want: []string{"plugins/newplugin/main.go"},
		},
		{
			name: "nested package outside any plugin module",
			files: map[string]string{
				"plugins/other/sub/sub.go": "package sub\n",
			},
			want: []string{"plugins/other/sub/sub.go"},
		},
		{
			name: "test-only plugin without go.mod",
			files: map[string]string{
				"plugins/testonly/testonly_test.go": "package testonly\n",
			},
			want: []string{"plugins/testonly/testonly_test.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tc.files {
				write(t, root, rel, content)
			}
			got, err := pluginModuleViolations(root)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("pluginModuleViolations = %v, want %v", got, tc.want)
			}
		})
	}
}

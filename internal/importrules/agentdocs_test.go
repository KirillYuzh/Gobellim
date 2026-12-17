package importrules

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestAgentProtocolsExist(t *testing.T) {
	root := filepath.Join("..", "..")
	agents, err := os.ReadFile(filepath.Join(root, "AGENTS.md")) //nolint:gosec // G304: fixed repository path
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"docs/agent/BUGFIX_PROTOCOL.md",
		"docs/agent/HARNESS_AUDIT.md",
		"docs/agent/PLAN_PROTOCOL.md",
		"docs/agent/FEATURE_MAP.md",
		"docs/agent/WORKAROUNDS.md",
	} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(name))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.Contains(string(agents), name) {
			t.Errorf("AGENTS.md does not reference %s", name)
		}
	}
}

type featureRow struct {
	line   int
	entry  string
	status string
}

func loadFeatureMap(root string) ([]featureRow, error) {
	data, err := os.ReadFile(filepath.Join(root, "docs", "agent", "FEATURE_MAP.md")) //nolint:gosec // G304: fixed repository path
	if err != nil {
		return nil, err
	}

	pathCol, statusCol := -1, -1
	headerSeen := false
	var rows []featureRow
	for lineNo, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if !headerSeen {
			for i, cell := range cells {
				switch strings.ToLower(cell) {
				case "каталог/вход", "каталог / вход":
					pathCol = i
				case "статус":
					statusCol = i
				}
			}
			if pathCol >= 0 && statusCol >= 0 {
				headerSeen = true
			}
			continue
		}
		if len(cells) <= pathCol || len(cells) <= statusCol {
			continue
		}
		rows = append(rows, featureRow{
			line:   lineNo + 1,
			entry:  strings.Trim(strings.TrimSpace(cells[pathCol]), "`"),
			status: strings.ToLower(strings.TrimSpace(cells[statusCol])),
		})
	}
	if !headerSeen {
		return nil, errors.New("table header with «Каталог/вход» and «Статус» not found")
	}
	return rows, nil
}

func TestFeatureMapPathsExist(t *testing.T) {
	root := filepath.Join("..", "..")
	rows, err := loadFeatureMap(root)
	if err != nil {
		t.Fatalf("docs/agent/FEATURE_MAP.md: %v", err)
	}

	checked := 0
	for _, row := range rows {
		if row.status != "есть" {
			continue
		}
		if row.entry == "" {
			t.Errorf("docs/agent/FEATURE_MAP.md:%d: empty path", row.line)
			continue
		}
		if filepath.IsAbs(row.entry) {
			t.Errorf("docs/agent/FEATURE_MAP.md:%d: path %q must be relative to the repository root", row.line, row.entry)
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(row.entry))
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			t.Errorf("docs/agent/FEATURE_MAP.md:%d: path %q escapes the repository", row.line, row.entry)
			continue
		}
		if _, err := os.Stat(filepath.Join(root, clean)); err != nil {
			t.Errorf("docs/agent/FEATURE_MAP.md:%d: status «есть» points to missing path %q: %v", row.line, row.entry, err)
			continue
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("docs/agent/FEATURE_MAP.md: no rows with status «есть»")
	}
}

type featureListing struct {
	isDir bool
	clean string
}

// gitIgnoredDirs returns directories that .gitignore excludes from the
// repository. A temporary fixture without git metadata has none.
func gitIgnoredDirs(root string, dirs []string) map[string]bool {
	if len(dirs) == 0 {
		return nil
	}
	cmd := exec.CommandContext(context.Background(), "git", "check-ignore", "--stdin")
	cmd.Dir = root
	cmd.Stdin = strings.NewReader(strings.Join(dirs, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	ignored := make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			ignored[filepath.ToSlash(line)] = true
		}
	}
	return ignored
}

// unlistedGoDirs returns every Go package directory that no row with status
// «есть» covers. A directory row covers itself and its subpackages; a file row
// covers the package directory containing it.
func unlistedGoDirs(root string) ([]string, error) {
	rows, err := loadFeatureMap(root)
	if err != nil {
		return nil, err
	}

	var listed []featureListing
	for _, row := range rows {
		if row.status != "есть" || row.entry == "" || filepath.IsAbs(row.entry) {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(row.entry)))
		if clean == ".." || strings.HasPrefix(clean, "../") {
			continue
		}
		info, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(clean)))
		if statErr != nil {
			continue // TestFeatureMapPathsExist reports missing paths
		}
		listed = append(listed, featureListing{isDir: info.IsDir(), clean: clean})
	}

	dirs := make(map[string]bool)
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "node_modules" || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		relDir, relErr := filepath.Rel(root, filepath.Dir(path))
		if relErr != nil {
			return relErr
		}
		dirs[filepath.ToSlash(relDir)] = true
		return nil
	})
	if err != nil {
		return nil, err
	}

	candidates := make([]string, 0, len(dirs))
	for dir := range dirs {
		candidates = append(candidates, dir)
	}
	ignored := gitIgnoredDirs(root, candidates)

	var unlisted []string
	for dir := range dirs {
		if ignored[dir] {
			continue
		}
		covered := false
		for _, l := range listed {
			if l.isDir {
				if l.clean == "." || dir == l.clean || strings.HasPrefix(dir, l.clean+"/") {
					covered = true
					break
				}
			} else if filepath.ToSlash(filepath.Dir(filepath.FromSlash(l.clean))) == dir {
				covered = true
				break
			}
		}
		if !covered {
			unlisted = append(unlisted, dir)
		}
	}
	sort.Strings(unlisted)
	return unlisted, nil
}

func TestEveryGoPackageDirectoryIsInFeatureMap(t *testing.T) {
	unlisted, err := unlistedGoDirs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range unlisted {
		t.Errorf("docs/agent/FEATURE_MAP.md: Go package directory %q has no row with status «есть»", dir)
	}
}

func TestFeatureMapCoverageFixtures(t *testing.T) {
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
	root := t.TempDir()
	write(t, root, "docs/agent/FEATURE_MAP.md", strings.Join([]string{
		"| Возможность | Каталог/вход | Статус |",
		"| --- | --- | --- |",
		"| Core | `engine.go` | есть |",
		"| Flow | `flow/` | есть |",
		"| Future | `future/` | нет |",
		"",
	}, "\n"))
	write(t, root, "engine.go", "package gobellim\n")
	write(t, root, "flow/flow.go", "package flow\n")
	write(t, root, "flow/internal/sub/sub.go", "package sub\n")
	write(t, root, "future/future.go", "package future\n")
	write(t, root, "orphan/orphan.go", "package orphan\n")
	write(t, root, "testdata/fixture/fixture.go", "package fixture\n")

	got, err := unlistedGoDirs(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"future", "orphan"}
	if len(got) != len(want) {
		t.Fatalf("unlistedGoDirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unlistedGoDirs = %v, want %v", got, want)
		}
	}
}

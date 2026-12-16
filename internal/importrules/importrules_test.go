package importrules

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/KirillYuzh/Gobellim"

func importsOf(t *testing.T, path string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	out := make([]string, 0, len(file.Imports))
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatalf("%s: malformed import path %s: %v", path, imp.Path.Value, err)
		}
		out = append(out, importPath)
	}
	return out
}

func TestImportsOfUnquotesRawStringImport(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "raw.go")
	src := "package p\n\nimport `" + module + "/flow`\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	got := importsOf(t, path)
	if len(got) != 1 || got[0] != module+"/flow" {
		t.Fatalf("importsOf = %q, want [%s/flow]", got, module)
	}
}

func importPathMatches(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func importToRelDir(importPath string) (string, bool) {
	if importPath == module {
		return ".", true
	}
	if !strings.HasPrefix(importPath, module+"/") {
		return "", false
	}
	return filepath.FromSlash(strings.TrimPrefix(importPath, module+"/")), true
}

type pkgClass struct {
	kind   string // "root", "optional", "helper" or "other"
	family string
}

// pluginFamily groups packages of one plugin. A plugin with its own go.mod is
// identified by that module root; legacy plugins still in the root module fall
// back to the first directory under plugins/.
func pluginFamily(root, relDir string) string {
	plugins := filepath.Join(root, "plugins")
	dir := filepath.Join(root, filepath.FromSlash(relDir))
	for dir != plugins && dir != root && strings.HasPrefix(dir, plugins+string(filepath.Separator)) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			rel, err := filepath.Rel(root, dir)
			if err == nil {
				return filepath.ToSlash(rel)
			}
		}
		dir = filepath.Dir(dir)
	}
	rest := strings.TrimPrefix(filepath.ToSlash(relDir), "plugins/")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return "plugins/" + rest
}

func classify(root, relDir string) pkgClass {
	rel := filepath.ToSlash(relDir)
	switch {
	case rel == ".":
		return pkgClass{kind: "root", family: "root"}
	case rel == "flow" || strings.HasPrefix(rel, "flow/"):
		return pkgClass{kind: "optional", family: "flow"}
	case rel == "store/sql" || strings.HasPrefix(rel, "store/sql/"):
		return pkgClass{kind: "optional", family: "store/sql"}
	case rel == "eval" || strings.HasPrefix(rel, "eval/"):
		return pkgClass{kind: "optional", family: "eval"}
	case rel == "knowledge" || strings.HasPrefix(rel, "knowledge/"):
		return pkgClass{kind: "optional", family: "knowledge"}
	case rel == "memory" || strings.HasPrefix(rel, "memory/"):
		return pkgClass{kind: "optional", family: "memory"}
	case rel == "detect" || strings.HasPrefix(rel, "detect/"):
		return pkgClass{kind: "optional", family: "detect"}
	case rel == "httpapproval" || strings.HasPrefix(rel, "httpapproval/"):
		return pkgClass{kind: "optional", family: "httpapproval"}
	case rel == "plugins" || strings.HasPrefix(rel, "plugins/"):
		return pkgClass{kind: "optional", family: pluginFamily(root, rel)}
	}
	for _, helper := range []string{"testkit", "examples", "tools"} {
		if rel == helper || strings.HasPrefix(rel, helper+"/") {
			return pkgClass{kind: "helper", family: helper}
		}
	}
	return pkgClass{kind: "other", family: rel}
}

func TestRootDoesNotImportOptionalPackages(t *testing.T) {
	root := filepath.Join("..", "..")
	optional := []string{
		module + "/flow",
		module + "/testkit",
		module + "/store/sql",
		module + "/plugins",
		module + "/examples",
		module + "/eval",
		module + "/knowledge",
		module + "/memory",
		module + "/detect",
		module + "/httpapproval",
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		for _, imp := range importsOf(t, filepath.Join(root, e.Name())) {
			for _, prefix := range optional {
				if importPathMatches(imp, prefix) {
					t.Errorf("%s imports optional package %s", e.Name(), imp)
				}
			}
		}
	}
}

// Optional runtime packages may import the root, and store/sql may import
// flow. They must not import each other or test helpers.
func TestOptionalRuntimePackagesDoNotImportEachOther(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, subtree := range []string{"flow", "store/sql", "plugins", "eval", "knowledge", "memory", "detect", "httpapproval"} {
		dir := filepath.Join(root, filepath.FromSlash(subtree))
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			relFile, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			relFile = filepath.ToSlash(relFile)
			source := classify(root, filepath.Dir(relFile))
			if source.kind != "optional" {
				return nil
			}
			for _, imp := range importsOf(t, path) {
				relImp, ok := importToRelDir(imp)
				if !ok {
					continue
				}
				target := classify(root, relImp)
				switch target.kind {
				case "optional":
					if source.family == target.family {
						continue
					}
					if source.family == "store/sql" && target.family == "flow" {
						continue
					}
					if source.family == "httpapproval" && target.family == "flow" {
						continue
					}
					t.Errorf("%s imports optional runtime package %s (%s -> %s)", relFile, imp, source.family, target.family)
				case "helper":
					t.Errorf("%s imports test helper %s", relFile, imp)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

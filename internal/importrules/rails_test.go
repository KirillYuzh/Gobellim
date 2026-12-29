package importrules

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type goSource struct {
	rel  string
	file *ast.File
	fset *token.FileSet
}

func walkGoSources(t *testing.T, includeTests bool, fn func(goSource)) {
	t.Helper()
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		if !includeTests && strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if parseErr != nil {
			t.Fatalf("%s: %v", filepath.ToSlash(rel), parseErr)
		}
		fn(goSource{rel: filepath.ToSlash(rel), file: file, fset: fset})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNoInitBlankImportsOrReflectRegistration(t *testing.T) {
	walkGoSources(t, false, func(src goSource) {
		for _, decl := range src.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name.Name == "init" {
				t.Errorf("%s: func init() is forbidden; constructors must be called explicitly", src.rel)
			}
		}
		for _, imp := range src.file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Errorf("%s: malformed import path %s: %v", src.rel, imp.Path.Value, err)
				continue
			}
			if imp.Name != nil && imp.Name.Name == "_" {
				t.Errorf("%s: blank import %s is forbidden; pass dependencies explicitly", src.rel, path)
			}
			if strings.HasPrefix(src.rel, "plugins/") && path == "reflect" {
				t.Errorf("%s: plugins must not use reflect registration", src.rel)
			}
		}
	})
}

func TestGateIsTheOnlyToolExecutionPath(t *testing.T) {
	root := filepath.Join("..", "..")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	gateCalls := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, filepath.Join(root, e.Name()), nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "run" {
				return true
			}
			if e.Name() == "gate.go" {
				gateCalls++
				return true
			}
			t.Errorf("%s:%d: tool execution .run() outside gate.go", e.Name(), fset.Position(call.Pos()).Line)
			return true
		})
	}
	if gateCalls == 0 {
		t.Error("gate.go: no tool execution call found; the structural check is stale")
	}
}

func TestRootDoesNotCallTimeNowOutsideClock(t *testing.T) {
	root := filepath.Join("..", "..")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") || e.Name() == "claims.go" || e.Name() == "engine.go" {
			continue
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, filepath.Join(root, e.Name()), nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if ok && id.Name == "time" && sel.Sel.Name == "Now" {
				t.Errorf("%s:%d: time.Now() bypasses the injected clock", e.Name(), fset.Position(sel.Pos()).Line)
			}
			return true
		})
	}
}

func TestNoLegacyOrV2Duplicates(t *testing.T) {
	pathRE := regexp.MustCompile(`(?i)(^|[-_])(v2|legacy)($|[-_.])`)
	nameRE := regexp.MustCompile(`(?i)(^|_)(v2|legacy)($|_)`)
	walkGoSources(t, true, func(src goSource) {
		for _, part := range strings.Split(src.rel, "/") {
			if pathRE.MatchString(part) {
				t.Errorf("%s: legacy/V2 file or directory name is forbidden", src.rel)
				break
			}
		}
		for _, decl := range src.file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if nameRE.MatchString(d.Name.Name) {
					t.Errorf("%s: %s looks like a V2/Legacy duplicate", src.rel, d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if nameRE.MatchString(s.Name.Name) {
							t.Errorf("%s: %s looks like a V2/Legacy duplicate", src.rel, s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if nameRE.MatchString(id.Name) {
								t.Errorf("%s: %s looks like a V2/Legacy duplicate", src.rel, id.Name)
							}
						}
					}
				}
			}
		}
	})
}

func TestWorkaroundsAreListed(t *testing.T) {
	root := filepath.Join("..", "..")
	listed, err := os.ReadFile(filepath.Join(root, "docs", "agent", "WORKAROUNDS.md")) //nolint:gosec // G304: fixed repository path
	if err != nil {
		t.Fatalf("docs/agent/WORKAROUNDS.md: %v", err)
	}
	markerRE := regexp.MustCompile(`WORKAROUND\([^)]*\)|shortcut:\s*[^\n]+`)
	walkGoSources(t, false, func(src goSource) {
		for _, group := range src.file.Comments {
			for _, c := range group.List {
				for _, marker := range markerRE.FindAllString(c.Text, -1) {
					if !strings.Contains(string(listed), strings.TrimSpace(marker)) {
						t.Errorf("%s: %s is not listed in docs/agent/WORKAROUNDS.md", src.rel, marker)
					}
				}
			}
		}
	})
}

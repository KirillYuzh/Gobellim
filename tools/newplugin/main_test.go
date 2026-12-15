package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFeatureMap(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "docs", "agent", "FEATURE_MAP.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	content := "| Возможность | Каталог/вход | Статус |\n| --- | --- | --- |\n| Core | `engine.go` | есть |\n\nЗаметка.\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateModelPlugin(t *testing.T) {
	root := t.TempDir()
	writeFeatureMap(t, root)
	if err := generate(root, "example.com/core", "model", "echo"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "plugins", "model", "echo")
	for _, name := range []string{"go.mod", "README.md", "echo.go", "echo_test.go"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // G304: path is under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"module example.com/core/plugins/model/echo",
		"require example.com/core v0.0.0",
		"replace example.com/core => ../../..",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("go.mod missing %q:\n%s", want, text)
		}
	}
	testData, err := os.ReadFile(filepath.Join(dir, "echo_test.go")) //nolint:gosec // G304: path is under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(testData), "testkit/contract") {
		t.Error("generated test does not use testkit/contract")
	}
	featureMap, err := os.ReadFile(filepath.Join(root, "docs", "agent", "FEATURE_MAP.md")) //nolint:gosec // G304: path is under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(featureMap), "plugins/model/echo/") {
		t.Errorf("FEATURE_MAP missing generated plugin:\n%s", featureMap)
	}
	if err := generate(root, "example.com/core", "model", "echo"); err == nil {
		t.Fatal("second generate must fail for an existing target")
	}
}

func TestGenerateAuditPlugin(t *testing.T) {
	root := t.TempDir()
	writeFeatureMap(t, root)
	if err := generate(root, "example.com/core", "audit", "sink"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "plugins", "audit", "sink", "sink.go")) //nolint:gosec // G304: path is under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Emit(") || !strings.Contains(string(data), "Close(") {
		t.Errorf("sink skeleton does not implement the port:\n%s", data)
	}
}

func TestGenerateRejectsInvalidInput(t *testing.T) {
	root := t.TempDir()
	writeFeatureMap(t, root)
	for _, tc := range []struct {
		kind, name string
	}{
		{"model", "Bad-Name"},
		{"model", "1abc"},
		{"unknown", "ok"},
		{"", "ok"},
	} {
		if err := generate(root, defaultModule, tc.kind, tc.name); err == nil {
			t.Errorf("generate(%q, %q) succeeded, want error", tc.kind, tc.name)
		}
	}
}

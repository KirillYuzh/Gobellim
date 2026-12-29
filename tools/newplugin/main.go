// Command newplugin creates a plugin module skeleton under plugins/<kind>/<name>.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

const defaultModule = "github.com/KirillYuzh/Gobellim"

func main() {
	kind := flag.String("kind", "", "plugin kind: model or audit")
	name := flag.String("name", "", "plugin name (lowercase Go package name)")
	root := flag.String("root", ".", "repository root")
	module := flag.String("module", defaultModule, "core module path")
	flag.Parse()

	if err := generate(*root, *module, *kind, *name); err != nil {
		fmt.Fprintf(os.Stderr, "newplugin: %v\n", err)
		os.Exit(1)
	}
}

type pluginSpec struct {
	kind   string
	name   string
	file   string
	test   string
	readme string
}

func generate(root, module, kind, name string) error {
	if root == "" {
		root = "."
	}
	if module == "" {
		module = defaultModule
	}
	if !nameRE.MatchString(name) || token.Lookup(name).IsKeyword() || name == "main" {
		return fmt.Errorf("invalid plugin name %q: use a lowercase Go identifier that is not a keyword or main", name)
	}
	spec, ok := specFor(kind, name)
	if !ok {
		return fmt.Errorf("unsupported kind %q: supported kinds are model and audit", kind)
	}

	dir := filepath.Join(root, "plugins", kind, name)
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("target already exists: %s", filepath.ToSlash(filepath.Join("plugins", kind, name)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()

	rel, err := filepath.Rel(dir, root)
	if err != nil {
		return err
	}
	goMod := fmt.Sprintf("module %s/plugins/%s/%s\n\ngo 1.24.0\n\nrequire %s v0.0.0\n\nreplace %s => %s\n",
		module, kind, name, module, module, filepath.ToSlash(rel))

	files := map[string]string{
		"go.mod":          goMod,
		"README.md":       spec.readme,
		name + ".go":      spec.file,
		name + "_test.go": spec.test,
	}
	for file, content := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			return err
		}
	}
	if err := addFeatureMapRow(root, kind, name); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func specFor(kind, name string) (pluginSpec, bool) {
	switch kind {
	case "model":
		return pluginSpec{
			kind: kind,
			name: name,
			readme: fmt.Sprintf(`# plugins/model/%s

Отдельный Go-модуль: адаптер `+"`gobellim.Model`"+` для %s.

- Конструктор: `+"`New(Config) (*Model, error)`"+`.
- Проходит контракт порта через `+"`testkit/contract`"+`.
- Замените заглушку `+"`Chat`"+` реальным вызовом провайдера.
`, name, name),
			file: fmt.Sprintf(`// Package %s implements a gobellim.Model adapter.
package %s

import (
	"context"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// Config configures the adapter.
type Config struct {
	Model string
}

// Model implements gobellim.Model.
type Model struct {
	cfg Config
}

var _ gobellim.Model = (*Model)(nil)

// New builds a Model.
func New(cfg Config) (*Model, error) {
	return &Model{cfg: cfg}, nil
}

// Chat sends one request to the provider.
func (m *Model) Chat(ctx context.Context, _ gobellim.Request) (gobellim.Response, error) {
	if err := ctx.Err(); err != nil {
		return gobellim.Response{}, err
	}
	// Replace this placeholder with the provider call.
	return gobellim.Response{
		Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: "{}"},
		FinishReason: gobellim.FinishStop,
		Model:        m.cfg.Model,
	}, nil
}
`, name, name),
			test: fmt.Sprintf(`package %s

import (
	"testing"

	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

func TestModelContract(t *testing.T) {
	m, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	contract.CheckModel(t, m)
}
`, name),
		}, true
	case "audit":
		return pluginSpec{
			kind: kind,
			name: name,
			readme: fmt.Sprintf(`# plugins/audit/%s

Отдельный Go-модуль: реализация `+"`gobellim.Sink`"+` для %s.

- Конструктор: `+"`New(Config) (*Sink, error)`"+`, закрытие `+"`Close(ctx)`"+`.
- Проходит контракт порта через `+"`testkit/contract`"+`.
- Реализуйте `+"`Emit`"+` без логирования секретов и блокировки вызывающей стороны.
`, name, name),
			file: fmt.Sprintf(`// Package %s implements a gobellim.Sink.
package %s

import (
	"context"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// Config configures the sink.
type Config struct{}

// Sink implements gobellim.Sink.
type Sink struct {
	cfg Config
}

var _ gobellim.Sink = (*Sink)(nil)

// New builds a Sink.
func New(cfg Config) (*Sink, error) {
	return &Sink{cfg: cfg}, nil
}

// Emit accepts one audit event without blocking the caller.
func (s *Sink) Emit(_ context.Context, _ gobellim.Event) {}

// Close flushes queued events.
func (s *Sink) Close(_ context.Context) error {
	return nil
}
`, name, name),
			test: fmt.Sprintf(`package %s

import (
	"context"
	"testing"
	"time"

	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

func TestSinkContract(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	contract.CheckSink(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
`, name),
		}, true
	default:
		return pluginSpec{}, false
	}
}

func addFeatureMapRow(root, kind, name string) error {
	path := filepath.Join(root, "docs", "agent", "FEATURE_MAP.md")
	data, err := os.ReadFile(path) //nolint:gosec // G304: repository file chosen by the caller
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	lastTable := -1
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "|") {
			lastTable = i
		}
	}
	if lastTable < 0 {
		return errors.New("docs/agent/FEATURE_MAP.md: table not found")
	}
	row := fmt.Sprintf("| %s %s plugin | `plugins/%s/%s/` | есть |", name, kind, kind, name)
	lines = append(lines[:lastTable+1], append([]string{row}, lines[lastTable+1:]...)...)
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600) //nolint:gosec // G703: root is chosen by the developer running the generator
}

package docscheck

import (
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// markdownLinkRE matches [text](target) and ![alt](target), including a link
// whose text contains an image: [![alt](img)](target).
var markdownLinkRE = regexp.MustCompile(`\[(?:[^\[\]]|\[[^\[\]]*\])*\]\(([^)]*)\)`)

var uriSchemeRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)

// repositoryMarkdownFiles returns the root Markdown files and every .md under
// docs/. A new page under docs/ is covered without touching this test.
func repositoryMarkdownFiles(t *testing.T, root string) []string {
	t.Helper()
	files := make([]string, 0, 32)
	for _, name := range []string{
		"README.md", "README.ru.md", "AGENTS.md", "DESIGN.md",
		"SECURITY.md", "SECURITY.ru.md",
	} {
		files = append(files, filepath.Join(root, name))
	}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk docs: %v", err)
	}
	return files
}

// relativeLinkTarget extracts the local path from a Markdown link target. It
// returns ok=false for external URLs, pure anchors, query-only targets and
// anything that is not a repository path.
func relativeLinkTarget(raw string) (string, bool) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", false
	}
	if strings.HasPrefix(target, "<") {
		end := strings.IndexByte(target, '>')
		if end < 0 {
			return "", false
		}
		target = target[1:end]
	} else if i := strings.IndexAny(target, " \t"); i >= 0 {
		// Drop an optional Markdown title: (path "title").
		target = target[:i]
	}
	target = strings.TrimSpace(target)
	if target == "" || strings.HasPrefix(target, "#") {
		return "", false
	}
	lower := strings.ToLower(target)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(target, "//") ||
		uriSchemeRE.MatchString(target) {
		return "", false
	}
	if i := strings.IndexAny(target, "#?"); i >= 0 {
		target = target[:i]
	}
	if target == "" {
		return "", false
	}
	if unescaped, err := url.PathUnescape(target); err == nil {
		target = unescaped
	}
	return target, true
}

// fenceRun counts the leading run of a fence character (``` or ~~~).
func fenceRun(line string) int {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return 0
	}
	n := 0
	for n < len(line) && line[n] == line[0] {
		n++
	}
	return n
}

// stripInlineCode blanks out Markdown code spans so an API signature in
// backticks, such as `NewTask[In, Out](engine, cfg)`, is not read as a link.
func stripInlineCode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inCode := false
	fenceLen := 0
	for i := 0; i < len(s); {
		if s[i] != '`' {
			if !inCode {
				b.WriteByte(s[i])
			}
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		run := j - i
		if !inCode {
			inCode = true
			fenceLen = run
			b.WriteByte(' ')
		} else if run == fenceLen {
			inCode = false
			fenceLen = 0
		}
		i = j
	}
	return b.String()
}

func TestMarkdownRelativeLinksExist(t *testing.T) {
	root := filepath.Join("..", "..")
	files := repositoryMarkdownFiles(t, root)
	checked := 0
	for _, path := range files {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		// The path is a fixed repository file or a Markdown file found under
		// docs/; no caller supplies it.
		b, err := os.ReadFile(path) //nolint:gosec // G304: fixed repository paths
		if err != nil {
			t.Fatalf("%s: %v", filepath.ToSlash(rel), err)
		}
		var fenceChar byte
		fenceLen := 0
		for i, line := range strings.Split(string(b), "\n") {
			trimmed := strings.TrimSpace(line)
			if fenceLen == 0 {
				if n := fenceRun(trimmed); n >= 3 {
					fenceChar = trimmed[0]
					fenceLen = n
					continue
				}
			} else {
				if n := fenceRun(trimmed); n >= fenceLen && trimmed[0] == fenceChar && strings.TrimSpace(trimmed[n:]) == "" {
					fenceChar = 0
					fenceLen = 0
				}
				continue
			}
			for _, m := range markdownLinkRE.FindAllStringSubmatch(stripInlineCode(line), -1) {
				target, ok := relativeLinkTarget(m[1])
				if !ok {
					continue
				}
				checked++
				var resolved string
				if strings.HasPrefix(target, "/") {
					resolved = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(target, "/")))
				} else {
					resolved = filepath.Join(filepath.Dir(path), filepath.FromSlash(target))
				}
				if _, err := os.Stat(resolved); err != nil {
					t.Errorf("%s:%d: link target %q does not exist", filepath.ToSlash(rel), i+1, strings.TrimSpace(m[1]))
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no relative Markdown links found; the scan is broken")
	}
}

var securityTestRefRE = regexp.MustCompile("`((?:Test|Fuzz)[A-Za-z0-9_]+)`")

// TestSecurityDocumentedTestsExist guards the guarantee-to-test table in
// SECURITY.md and SECURITY.ru.md: a renamed test would leave the table claiming
// coverage that no longer exists.
func TestSecurityDocumentedTestsExist(t *testing.T) {
	root := filepath.Join("..", "..")
	locations := make(map[string][]string)
	for _, name := range []string{"SECURITY.md", "SECURITY.ru.md"} {
		rel := name
		data, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // G304: fixed repository paths
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, m := range securityTestRefRE.FindAllStringSubmatch(line, -1) {
				locations[m[1]] = append(locations[m[1]], rel+":"+strconv.Itoa(i+1))
			}
		}
	}
	if len(locations) == 0 {
		t.Fatal("no Test/Fuzz references found in SECURITY docs; the scan is broken")
	}

	names := make([]string, 0, len(locations))
	for name := range locations {
		names = append(names, name)
	}
	sort.Strings(names)

	found := make(map[string]bool, len(names))
	excluded := map[string]bool{
		".git": true, ".gocache": true, ".gomodcache": true, "node_modules": true,
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && excluded[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // G304: repository source file
		if readErr != nil {
			t.Fatalf("%s: %v", path, readErr)
		}
		src := string(data)
		for _, name := range names {
			if !found[name] && strings.Contains(src, "func "+name+"(") {
				found[name] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}

	for _, name := range names {
		if !found[name] {
			t.Errorf("%s is referenced by %s but has no func definition in any .go file",
				name, strings.Join(locations[name], ", "))
		}
	}
}

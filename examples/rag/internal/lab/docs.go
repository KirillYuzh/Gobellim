package lab

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KirillYuzh/Gobellim/knowledge"
)

var (
	summaryLinkRE = regexp.MustCompile(`\]\(([^)\s#]+\.md)(?:#[^)]*)?\)`)
	mdLinkRE      = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	tagRE         = regexp.MustCompile(`<[^>]+>`)
)

// Document is one Rust Reference markdown file.
type Document struct {
	Path  string
	Title string
	Text  string
	Links []string
}

// Chunk is one indexed unit plus its source metadata.
type Chunk struct {
	ID          string
	Collection  string
	Path        string
	DocumentID  string
	Title       string
	Section     string
	Heading     string
	Level       int
	Text        string
	ParentID    string
	Metadata    map[string]string
	Sensitivity knowledge.Sensitivity
}

// ParentChunk is a full section/window text used by parent-child recipes.
type ParentChunk struct {
	ID         string
	Collection string
	DocumentID string
	Text       string
	Path       string
	Title      string
	Section    string
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func loadRustReference(srcDir string) ([]Document, error) {
	summaryPath := filepath.Join(srcDir, "SUMMARY.md")
	summary, err := os.ReadFile(summaryPath)
	if err != nil {
		return nil, fmt.Errorf("read SUMMARY.md: %w", err)
	}
	seen := make(map[string]bool)
	var docs []Document
	for _, m := range summaryLinkRE.FindAllStringSubmatch(string(summary), -1) {
		rel := path.Clean(m[1])
		if rel == "SUMMARY.md" || strings.HasPrefix(rel, "../") || path.IsAbs(rel) || seen[rel] {
			continue
		}
		seen[rel] = true
		filePath := filepath.Join(srcDir, filepath.FromSlash(rel))
		data, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		text := string(data)
		docs = append(docs, Document{
			Path:  rel,
			Title: documentTitle(text, rel),
			Text:  text,
			Links: extractLinks(rel, text),
		})
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].Path < docs[j].Path })
	return docs, nil
}

func documentTitle(text, fallback string) string {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") && !strings.HasPrefix(trimmed, "##") {
			title := cleanInline(strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")))
			if title != "" {
				return title
			}
		}
	}
	base := path.Base(fallback)
	return strings.TrimSuffix(base, path.Ext(base))
}

func cleanInline(s string) string {
	s = mdLinkRE.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "`", "")
	s = tagRE.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	return s
}

func extractLinks(fromPath, text string) []string {
	var links []string
	seen := make(map[string]bool)
	for _, m := range mdLinkRE.FindAllStringSubmatch(text, -1) {
		target := strings.TrimSpace(m[2])
		if idx := strings.IndexByte(target, '#'); idx >= 0 {
			target = target[:idx]
		}
		if target == "" || strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:") {
			continue
		}
		if !strings.HasSuffix(target, ".md") {
			continue
		}
		resolved := path.Clean(path.Join(path.Dir(fromPath), target))
		if strings.HasPrefix(resolved, "../") || path.IsAbs(resolved) {
			continue
		}
		if !seen[resolved] {
			seen[resolved] = true
			links = append(links, resolved)
		}
	}
	return links
}

type rawSection struct {
	key      string
	heading  string
	section  string
	level    int
	parent   string
	order    int
	content  []string
	children []string
}

// parseSections splits a markdown document by headings, keeping the heading
// hierarchy. Code fences are ignored for heading detection.
func parseSections(doc Document) []rawSection {
	lines := strings.Split(doc.Text, "\n")
	var stack []*rawSection
	var sections []*rawSection
	byKey := make(map[string]*rawSection)
	inFence := false
	var current *rawSection
	order := 0

	ensureRoot := func() *rawSection {
		if len(stack) == 0 {
			sec := &rawSection{
				key:     shortHash(doc.Path + "|root"),
				heading: doc.Title,
				level:   0,
				order:   order,
				section: doc.Title,
			}
			order++
			stack = []*rawSection{sec}
			sections = append(sections, sec)
			byKey[sec.key] = sec
			current = sec
		}
		return stack[0]
	}

	newSection := func(level int, heading string) *rawSection {
		ensureRoot()
		for len(stack) > 1 && stack[len(stack)-1].level >= level {
			stack = stack[:len(stack)-1]
		}
		for len(stack) > 0 && stack[len(stack)-1].level >= level && stack[len(stack)-1].level != 0 {
			stack = stack[:len(stack)-1]
		}
		parent := stack[len(stack)-1]
		chain := make([]string, 0, len(stack)+1)
		for i := 1; i < len(stack); i++ {
			chain = append(chain, stack[i].heading)
		}
		chain = append(chain, heading)
		sectionName := doc.Title
		if len(chain) > 0 {
			sectionName = doc.Title + " > " + strings.Join(chain, " > ")
		}
		key := shortHash(doc.Path + "|" + sectionName)
		sec := &rawSection{
			key:     key,
			heading: heading,
			section: sectionName,
			level:   level,
			parent:  parent.key,
			order:   order,
		}
		order++
		parent.children = append(parent.children, key)
		stack = append(stack, sec)
		sections = append(sections, sec)
		byKey[key] = sec
		return sec
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
		}
		if !inFence && strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			if level >= 1 && level <= 6 && (len(trimmed) == level || trimmed[level] == ' ') {
				heading := cleanInline(strings.TrimSpace(trimmed[level:]))
				if heading != "" {
					current = newSection(level, heading)
					continue
				}
			}
		}
		if current == nil {
			current = ensureRoot()
		}
		current.content = append(current.content, line)
	}
	_ = byKey
	return valueSections(sections)
}

func valueSections(in []*rawSection) []rawSection {
	out := make([]rawSection, len(in))
	for i, s := range in {
		out[i] = *s
	}
	return out
}

func cleanSectionText(lines []string) string {
	text := strings.Join(lines, "\n")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	paras := splitParagraphs(text)
	kept := make([]string, 0, len(paras))
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "```") || strings.HasPrefix(p, "~~~") {
			kept = append(kept, p)
			continue
		}
		kept = append(kept, strings.Join(strings.Fields(p), " "))
	}
	return strings.Join(kept, "\n\n")
}

func splitParagraphs(text string) []string {
	var out []string
	var buf []string
	inFence := false
	flush := func() {
		if len(buf) > 0 {
			out = append(out, strings.Join(buf, "\n"))
			buf = nil
		}
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			if !inFence {
				flush()
				inFence = true
				buf = append(buf, line)
				continue
			}
			inFence = false
			buf = append(buf, line)
			flush()
			continue
		}
		if inFence {
			buf = append(buf, line)
			continue
		}
		if trimmed == "" {
			flush()
			continue
		}
		buf = append(buf, line)
	}
	flush()
	return out
}

func splitLongBlock(block string, maxBytes int) []string {
	if len(block) <= maxBytes {
		return []string{block}
	}
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
	}
	for _, sent := range splitSentences(block) {
		for len(sent) > maxBytes {
			cut := maxBytes
			for cut > 0 && !utf8.RuneStart(sent[cut]) {
				cut--
			}
			if cut == 0 {
				cut = maxBytes
			}
			if cur.Len() > 0 {
				flush()
			}
			out = append(out, strings.TrimSpace(sent[:cut]))
			sent = sent[cut:]
		}
		if cur.Len() > 0 && cur.Len()+len(sent)+1 > maxBytes {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		cur.WriteString(sent)
	}
	flush()
	if len(out) == 0 {
		return []string{block[:maxBytes]}
	}
	return out
}

func chunkText(text string, targetBytes, maxBytes int) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	paras := splitParagraphs(text)
	var chunks []string
	var cur strings.Builder
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			chunks = append(chunks, strings.TrimSpace(cur.String()))
		}
		cur.Reset()
	}
	for _, para := range paras {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		if len(para) > maxBytes {
			flush()
			for _, piece := range splitLongBlock(para, maxBytes) {
				chunks = append(chunks, piece)
			}
			continue
		}
		if cur.Len() > 0 && cur.Len()+2+len(para) > targetBytes {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(para)
		if cur.Len() >= targetBytes {
			flush()
		}
	}
	flush()
	return chunks
}

// buildBaseChunks turns documents into retrieval chunks plus section parents.
func buildBaseChunks(docs []Document) ([]Chunk, []ParentChunk) {
	const (
		targetBytes = 900
		maxBytes    = 1400
	)
	var chunks []Chunk
	var parents []ParentChunk
	for _, doc := range docs {
		sections := parseSections(doc)
		for _, sec := range sections {
			ownText := cleanSectionText(sec.content)
			if strings.TrimSpace(ownText) == "" {
				continue
			}
			parentID := "p-" + shortHash(doc.Path+"|"+sec.section)
			texts := chunkText(ownText, targetBytes, maxBytes)
			for i, text := range texts {
				chunkID := "c-" + shortHash(fmt.Sprintf("%s|%s|%d", doc.Path, sec.section, i))
				meta := map[string]string{
					"path":    doc.Path,
					"title":   doc.Title,
					"section": sec.section,
					"heading": sec.heading,
					"level":   fmt.Sprintf("%d", sec.level),
				}
				chunks = append(chunks, Chunk{
					ID:          chunkID,
					Path:        doc.Path,
					DocumentID:  doc.Path,
					Title:       doc.Title,
					Section:     sec.section,
					Heading:     sec.heading,
					Level:       sec.level,
					Text:        text,
					ParentID:    parentID,
					Metadata:    meta,
					Sensitivity: knowledge.Public,
				})
			}
			parentText := ownText
			if len(parentText) > 24<<10 {
				parentText = parentText[:24<<10]
			}
			parents = append(parents, ParentChunk{
				ID:         parentID,
				DocumentID: doc.Path,
				Text:       parentText,
				Path:       doc.Path,
				Title:      doc.Title,
				Section:    sec.section,
			})
		}
	}
	return chunks, parents
}

// contextualChunks returns copies of chunks whose text starts with document
// and section context. This is the index-time part of Contextual Retrieval.
func contextualChunks(chunks []Chunk) []Chunk {
	out := make([]Chunk, len(chunks))
	for i, c := range chunks {
		out[i] = cloneChunk(c)
		out[i].Text = fmt.Sprintf("Document: %s\nPath: %s\nSection: %s\n\n%s", c.Title, c.Path, c.Section, c.Text)
	}
	return out
}

func cloneChunk(c Chunk) Chunk {
	out := c
	if c.Metadata != nil {
		out.Metadata = make(map[string]string, len(c.Metadata))
		for k, v := range c.Metadata {
			out.Metadata[k] = v
		}
	}
	return out
}

func tokenizeWords(text string) []string {
	text = strings.ToLower(text)
	return strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
}

func splitSentences(text string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	runes := []rune(text)
	for i, r := range runes {
		cur.WriteRune(r)
		if r == '.' || r == '?' || r == '!' || r == '\n' {
			if r == '.' {
				// Keep common abbreviations and decimals together when short.
				if i > 0 && unicode.IsDigit(runes[i-1]) {
					continue
				}
				if i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
					continue
				}
			}
			flush()
		}
	}
	flush()
	return out
}

func metadataMatches(meta map[string]string, filter map[string]string) bool {
	for k, v := range filter {
		if meta[k] != v {
			return false
		}
	}
	return true
}

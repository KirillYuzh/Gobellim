package detect

import (
	"encoding/json"
	"strconv"
	"strings"
)

const (
	// maxPlaceholderLen bounds a placeholder type name accepted by NewRuleset.
	maxPlaceholderLen = 64
	// maxTokenLen bounds a placeholder token Restorer may buffer while waiting
	// for its closing '>' so a stream of '<' bytes cannot grow pending forever.
	maxTokenLen = maxPlaceholderLen + 32
)

// Mapping is the opaque link between masked placeholders and original values.
// It never exposes the originals through a field; Restore and RestoreJSON are
// the only ways to turn a placeholder back into its value. A nil Mapping is
// an empty mapping.
type Mapping struct {
	values map[string]string
}

// Len returns the number of placeholders in the mapping.
func (m *Mapping) Len() int {
	if m == nil {
		return 0
	}
	return len(m.values)
}

// Restore replaces every known placeholder in text with its original value.
// Placeholders that this mapping did not mint are left as text: an unknown
// token never injects a value the mapping does not own.
func (m *Mapping) Restore(text string) string {
	r := NewRestorer(m, false)
	return r.Write(text) + r.Flush()
}

// RestoreJSON is Restore for JSON text: each inserted original is escaped as a
// JSON string body, so a value with quotes, backslashes or newlines keeps the
// surrounding JSON valid. Unknown placeholders stay as they are.
func (m *Mapping) RestoreJSON(text string) string {
	r := NewRestorer(m, true)
	return r.Write(text) + r.Flush()
}

// Restorer restores placeholders in a stream of chunks. Write may split a
// placeholder across chunks; it holds at most one potential token and returns
// the text that is already safe to emit. Flush ends the stream and returns any
// held text unchanged.
type Restorer struct {
	mapping    *Mapping
	jsonEscape bool
	pending    string
}

// NewRestorer returns a streaming restorer over m. jsonEscape selects JSON
// string escaping for inserted originals.
func NewRestorer(m *Mapping, jsonEscape bool) *Restorer {
	return &Restorer{mapping: m, jsonEscape: jsonEscape}
}

// Write consumes one chunk and returns the restored prefix that can be emitted
// now. A trailing partial placeholder is kept until the next Write or Flush.
func (r *Restorer) Write(chunk string) string {
	if r.mapping == nil || len(r.mapping.values) == 0 {
		return chunk
	}
	r.pending += chunk
	return r.process(false)
}

// Flush emits whatever remains held by Write. An incomplete placeholder is
// emitted as literal text.
func (r *Restorer) Flush() string {
	if r.pending == "" {
		return ""
	}
	pending := r.pending
	r.pending = ""
	return pending
}

func (r *Restorer) process(final bool) string {
	var out strings.Builder
	for len(r.pending) > 0 {
		lt := strings.IndexByte(r.pending, '<')
		if lt < 0 {
			out.WriteString(r.pending)
			r.pending = ""
			break
		}
		if lt > 0 {
			out.WriteString(r.pending[:lt])
			r.pending = r.pending[lt:]
		}
		token, consumed, complete := scanTokenPrefix(r.pending)
		if !complete {
			if len(r.pending) > maxTokenLen {
				out.WriteByte('<')
				r.pending = r.pending[1:]
				continue
			}
			if final {
				out.WriteString(r.pending)
				r.pending = ""
			}
			break
		}
		raw := r.pending[:consumed]
		r.pending = r.pending[consumed:]
		if _, _, ok := parsePlaceholderToken(token); ok {
			if val, found := r.mapping.values[token]; found {
				out.WriteString(r.escape(val))
				continue
			}
		}
		out.WriteString(raw)
	}
	return out.String()
}

func (r *Restorer) escape(value string) string {
	if !r.jsonEscape {
		return value
	}
	b, err := json.Marshal(value)
	if err != nil {
		// A string always marshals; keep the value out rather than risk breaking
		// surrounding JSON if that ever changes.
		return ""
	}
	return string(b[1 : len(b)-1])
}

// scanTokenPrefix examines s starting with '<'. It returns:
//   - consumed > 0 and complete true when a literal token ending at '>' was
//     seen; token is the full literal (without any trailing text),
//   - complete false when s ends inside a possible token.
//
// When the prefix cannot become a placeholder token (a non-word character
// before '>'), it returns consumed = 1 and complete true for the single '<' so
// the caller emits it and keeps scanning the rest.
func scanTokenPrefix(s string) (token string, consumed int, complete bool) {
	if len(s) == 0 || s[0] != '<' {
		return "", 0, false
	}
	i := 1
	for i < len(s) {
		c := s[i]
		if isWordChar(c) {
			i++
			if i > maxTokenLen {
				return "<", 1, true
			}
			continue
		}
		if c == '>' {
			return s[:i+1], i + 1, true
		}
		return "<", 1, true
	}
	return "", 0, false
}

func isWordChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func isWordString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isWordChar(s[i]) {
			return false
		}
	}
	return true
}

// parsePlaceholderToken parses <TYPE_N>. The type may contain underscores, so
// the last underscore separates it from the positive decimal index.
// maxPlaceholderIndex bounds placeholder numbering. A literal with a larger
// index is not a mapping token; treating it as one would overflow the counter
// that allocates the next placeholder.
const maxPlaceholderIndex = 1_000_000_000

func parsePlaceholderToken(token string) (typ string, index int, ok bool) {
	if len(token) < 5 || token[0] != '<' || token[len(token)-1] != '>' {
		return "", 0, false
	}
	body := token[1 : len(token)-1]
	sep := strings.LastIndexByte(body, '_')
	if sep <= 0 || sep == len(body)-1 {
		return "", 0, false
	}
	typ = body[:sep]
	digits := body[sep+1:]
	if !isWordString(typ) {
		return "", 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "", 0, false
		}
	}
	index, err := strconv.Atoi(digits)
	if err != nil || index <= 0 || index > maxPlaceholderIndex {
		return "", 0, false
	}
	return typ, index, true
}

// scanPlaceholderLiterals visits every well-formed <TYPE_N> literal in text.
func scanPlaceholderLiterals(text string, visit func(token, typ string, index int)) {
	for i := 0; i < len(text); {
		lt := strings.IndexByte(text[i:], '<')
		if lt < 0 {
			return
		}
		pos := i + lt
		token, consumed, complete := scanTokenPrefix(text[pos:])
		if !complete {
			return
		}
		if consumed > 1 {
			if typ, index, ok := parsePlaceholderToken(token); ok {
				visit(token, typ, index)
			}
		}
		i = pos + consumed
	}
}

func formatPlaceholder(typ string, index int) string {
	return "<" + typ + "_" + strconv.Itoa(index) + ">"
}

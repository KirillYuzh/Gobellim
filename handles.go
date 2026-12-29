package gobellim

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

var (
	handleRE = regexp.MustCompile(`^<h[0-9]+>$`)
	// handleTokenRE finds a handle inside a longer string, which is what the
	// output needs: the model may put one in a sentence.
	handleTokenRE = regexp.MustCompile(`<h[0-9]+>`)
)

type handleEntry struct {
	value     string
	label     Label
	fromInput bool
}

// handleSet maps opaque references to values for one task run. The real value
// is never inserted into a prompt or a log.
type handleSet struct {
	next     int
	reserved map[string]struct{}
	byRef    map[string]handleEntry
	byValue  map[string]string
}

func newHandleSet() *handleSet {
	return &handleSet{
		reserved: make(map[string]struct{}),
		byRef:    make(map[string]handleEntry),
		byValue:  make(map[string]string),
	}
}

// put stores value and returns its handle. Identical values with identical
// labels share a handle so a repeated sensitive value does not inflate the
// context. The key
// includes integrity and sources: two equal strings with different provenance
// must never collapse into one label.
func (h *handleSet) put(value string, l Label) string {
	return h.putWith(value, l, false)
}

// putInput marks a handle as minted for a declared task input field, which is
// what a ground argument is allowed to reference.
func (h *handleSet) putInput(value string, l Label) string {
	return h.putWith(value, l, true)
}

func (h *handleSet) putWith(value string, l Label, fromInput bool) string {
	key := labelKey(l) + "\x00" + value
	if ref, ok := h.byValue[key]; ok {
		if e := h.byRef[ref]; fromInput && !e.fromInput {
			e.fromInput = true
			h.byRef[ref] = e
		}
		return ref
	}
	for {
		h.next++
		ref := fmt.Sprintf("<h%d>", h.next)
		if _, taken := h.reserved[ref]; taken {
			continue
		}
		h.byRef[ref] = handleEntry{value: value, label: l, fromInput: fromInput}
		h.byValue[key] = ref
		return ref
	}
}

// reserveTokens keeps literal handle-shaped strings from user or document text
// out of the minted namespace. A document may say "<h1>"; mapping that to a
// secret the model never saw is not a reference the user made.
func (h *handleSet) reserveTokens(s string) {
	for _, tok := range handleTokenRE.FindAllString(s, -1) {
		h.reserved[tok] = struct{}{}
	}
}

func (h *handleSet) reserveValue(v reflect.Value) {
	h.reserveReflect(v, make(map[uintptr]bool))
}

func (h *handleSet) reserveReflect(v reflect.Value, seen map[uintptr]bool) {
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return
		}
		ptr := v.Pointer()
		if seen[ptr] {
			return
		}
		seen[ptr] = true
		h.reserveReflect(v.Elem(), seen)
	case reflect.String:
		h.reserveTokens(v.String())
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			h.reserveReflect(v.Index(i), seen)
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			h.reserveReflect(iter.Value(), seen)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			sf := v.Type().Field(i)
			if sf.PkgPath != "" {
				continue
			}
			h.reserveReflect(v.Field(i), seen)
		}
	}
}

// escapeHandleLiterals rewrites a handle-shaped literal in model-visible
// untrusted text so it cannot be mistaken for a live reference.
func escapeHandleLiterals(s string) string {
	if !strings.Contains(s, "<h") {
		return s
	}
	return handleTokenRE.ReplaceAllStringFunc(s, func(tok string) string {
		return "\u2039" + tok[1:len(tok)-1] + "\u203a"
	})
}

func labelKey(l Label) string {
	var b strings.Builder
	b.WriteString(l.Integrity.String())
	b.WriteByte(0)
	b.WriteString(l.Sensitivity.String())
	for _, s := range l.Sources {
		b.WriteByte(0)
		b.WriteString(s.Kind)
		b.WriteByte(':')
		b.WriteString(s.ID)
	}
	return b.String()
}

func (h *handleSet) get(ref string) (handleEntry, bool) {
	e, ok := h.byRef[ref]
	return e, ok
}

func isHandleRef(s string) bool { return handleRE.MatchString(s) }

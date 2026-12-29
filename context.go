package gobellim

import (
	"context"
	"fmt"
	"reflect"
)

type principalContextKey struct{}

// WithPrincipal attaches the authenticated caller to ctx so optional packages
// that only see a context, such as a wrapping model, can label their audit
// events with the same principal.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext returns the principal attached by WithPrincipal, or the
// zero value when there is none.
func PrincipalFromContext(ctx context.Context) Principal {
	if ctx == nil {
		return Principal{}
	}
	p, _ := ctx.Value(principalContextKey{}).(Principal)
	return p
}

// ContextBlock is one piece of retrieved external text. Its integrity is always
// Untrusted; Sensitivity controls redaction only.
type ContextBlock struct {
	Text        string
	Source      SourceRef
	Sensitivity Sensitivity
}

// Context is untrusted external text (RAG knowledge, memory) that a Task may
// accept as an input field or a Tool may return. It can never carry Trusted
// integrity.
type Context struct {
	Blocks []ContextBlock
}

var contextType = reflect.TypeOf(Context{})

func isContextType(t reflect.Type) bool { return t == contextType }

// contextTypeOf reports whether t, after unwrapping pointers, is Context.
func contextTypeOf(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t == contextType
}

func validSensitivity(s Sensitivity) bool { return s <= Secret }

// renderContext validates and redacts blocks into the model-visible JSON shape.
// strict reports an invalid sensitivity as an error; otherwise it is clamped to
// Secret (fail-closed) for the redaction path that cannot return an error.
func renderContext(c Context, fallback SourceRef, hs *handleSet, strict bool) (any, Label, bool, error) {
	blocks := make([]any, 0, len(c.Blocks))
	var agg Label
	raised := false
	for _, b := range c.Blocks {
		sens := b.Sensitivity
		if !validSensitivity(sens) {
			if strict {
				return nil, Label{}, false, fmt.Errorf("%w: invalid context sensitivity %d", ErrInvalidConfig, b.Sensitivity)
			}
			sens = Secret
		}
		source := b.Source
		if source == (SourceRef{}) {
			source = fallback
		}
		l := Label{Integrity: Untrusted, Sensitivity: sens, Sources: []SourceRef{source}}
		text := b.Text
		if text != "" {
			text = redactString(text, l, hs)
			mergeLabel(&agg, l)
			raised = true
		}
		blocks = append(blocks, map[string]any{
			"Text":        text,
			"Source":      source,
			"Sensitivity": sens,
		})
	}
	rendered := map[string]any{"Blocks": blocks}
	if !raised {
		return rendered, Label{Integrity: Untrusted}, false, nil
	}
	return rendered, agg, true, nil
}

func contextFallback(base Label) SourceRef {
	if len(base.Sources) > 0 {
		return base.Sources[0]
	}
	return SourceRef{Kind: "context"}
}

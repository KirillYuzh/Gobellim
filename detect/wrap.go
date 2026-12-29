package detect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sort"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// ErrRejected is returned when a detector denied or escalated a request or a
// reply. The wrapped model was not called for an input rejection.
var ErrRejected = errors.New("detect: rejected by detector")

type chatWrapper struct {
	inner gobellim.Model
	proc  *Processor
}

// WrapModel wraps a Model so input detectors mask request text before it
// reaches the model, output detectors inspect the final reply, and originals
// are restored in the response. A Deny, Escalate or error fails the call.
func WrapModel(inner gobellim.Model, proc *Processor) (gobellim.Model, error) {
	if inner == nil || proc == nil {
		return nil, fmt.Errorf("%w: WrapModel requires a model and a processor", gobellim.ErrInvalidConfig)
	}
	return &chatWrapper{inner: inner, proc: proc}, nil
}

func (w *chatWrapper) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	return chatWithGuard(ctx, w.inner, w.proc, req)
}

type streamingWrapper struct {
	model  gobellim.Model
	stream gobellim.StreamingModel
	proc   *Processor
}

var (
	_ gobellim.Model          = (*streamingWrapper)(nil)
	_ gobellim.StreamingModel = (*streamingWrapper)(nil)
)

// WrapStreamingModel wraps a StreamingModel (which must also implement Model)
// so input masking and streaming restoration apply to Stream calls, and Chat
// behaves like WrapModel. Output detectors are rejected at construction
// because a streaming reply has no single final text to inspect; they are
// never silently ignored.
func WrapStreamingModel(inner gobellim.StreamingModel, proc *Processor) (gobellim.StreamingModel, error) {
	if inner == nil || proc == nil {
		return nil, fmt.Errorf("%w: WrapStreamingModel requires a streaming model and a processor", gobellim.ErrInvalidConfig)
	}
	model, ok := inner.(gobellim.Model)
	if !ok {
		return nil, fmt.Errorf("%w: streaming model must also implement Model", gobellim.ErrInvalidConfig)
	}
	if len(proc.output) > 0 {
		return nil, fmt.Errorf("%w: output detectors are not supported for streaming; configure Input only or use WrapModel", gobellim.ErrInvalidConfig)
	}
	return &streamingWrapper{model: model, stream: inner, proc: proc}, nil
}

func (w *streamingWrapper) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	return chatWithGuard(ctx, w.model, w.proc, req)
}

func (w *streamingWrapper) Stream(ctx context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		maskedReq, mapping, err := prepareRequest(ctx, w.proc, req)
		if err != nil {
			yield(gobellim.StreamUpdate{}, err)
			return
		}
		seq := w.stream.Stream(ctx, maskedReq)
		if seq == nil {
			yield(gobellim.StreamUpdate{}, fmt.Errorf("detect: wrapped model stream: nil sequence"))
			return
		}
		textRestorer := NewRestorer(mapping, false)
		type openCall struct {
			restorer *Restorer
			id       string
			name     string
		}
		open := make(map[int]*openCall)
		done := false
		for upd, serr := range seq {
			if serr != nil {
				yield(gobellim.StreamUpdate{}, serr)
				return
			}
			switch upd.Kind {
			case gobellim.StreamTextDelta:
				upd.Text = textRestorer.Write(upd.Text)
			case gobellim.StreamToolCallStart:
				open[upd.ToolCallIndex] = &openCall{
					restorer: NewRestorer(mapping, true),
					id:       upd.ToolCallID,
					name:     upd.ToolName,
				}
			case gobellim.StreamToolCallArgs:
				call, ok := open[upd.ToolCallIndex]
				if !ok {
					call = &openCall{restorer: NewRestorer(mapping, true), id: upd.ToolCallID, name: upd.ToolName}
					open[upd.ToolCallIndex] = call
				}
				upd.ArgsDelta = call.restorer.Write(upd.ArgsDelta)
			case gobellim.StreamToolCallEnd:
				if call, ok := open[upd.ToolCallIndex]; ok {
					if leftover := call.restorer.Flush(); leftover != "" {
						if !yield(gobellim.StreamUpdate{
							Kind:          gobellim.StreamToolCallArgs,
							ToolCallIndex: upd.ToolCallIndex,
							ToolCallID:    upd.ToolCallID,
							ToolName:      upd.ToolName,
							ArgsDelta:     leftover,
						}, nil) {
							return
						}
					}
					delete(open, upd.ToolCallIndex)
				}
			case gobellim.StreamDone:
				done = true
				if leftover := textRestorer.Flush(); leftover != "" {
					if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: leftover}, nil) {
						return
					}
				}
				indices := make([]int, 0, len(open))
				for idx := range open {
					indices = append(indices, idx)
				}
				sort.Ints(indices)
				for _, idx := range indices {
					call := open[idx]
					if leftover := call.restorer.Flush(); leftover != "" {
						if !yield(gobellim.StreamUpdate{
							Kind:          gobellim.StreamToolCallArgs,
							ToolCallIndex: idx,
							ToolCallID:    call.id,
							ToolName:      call.name,
							ArgsDelta:     leftover,
						}, nil) {
							return
						}
					}
				}
				open = make(map[int]*openCall)
			}
			if upd.Kind == gobellim.StreamTextDelta && upd.Text == "" {
				continue
			}
			if upd.Kind == gobellim.StreamToolCallArgs && upd.ArgsDelta == "" {
				continue
			}
			if !yield(upd, nil) {
				return
			}
		}
		if !done {
			yield(gobellim.StreamUpdate{}, fmt.Errorf("detect: wrapped model stream ended without completion"))
		}
	}
}

func chatWithGuard(ctx context.Context, inner gobellim.Model, proc *Processor, req gobellim.Request) (gobellim.Response, error) {
	maskedReq, mapping, err := prepareRequest(ctx, proc, req)
	if err != nil {
		return gobellim.Response{}, err
	}
	resp, err := inner.Chat(ctx, maskedReq)
	if err != nil {
		return gobellim.Response{}, err
	}
	resp = restoreResponse(resp, mapping)
	return inspectOutput(ctx, proc, resp)
}

func prepareRequest(ctx context.Context, proc *Processor, req gobellim.Request) (gobellim.Request, *Mapping, error) {
	out := req
	out.Messages = make([]gobellim.Message, len(req.Messages))
	for i, msg := range req.Messages {
		out.Messages[i] = msg
		if len(msg.ToolCalls) > 0 {
			out.Messages[i].ToolCalls = append([]gobellim.ToolCall(nil), msg.ToolCalls...)
		}
	}

	usedTokens := make(map[string]bool)
	maxIndex := make(map[string]int)
	reserve := func(text string) {
		scanPlaceholderLiterals(text, func(token, typ string, index int) {
			usedTokens[token] = true
			if index > maxIndex[typ] {
				maxIndex[typ] = index
			}
		})
	}
	for _, msg := range out.Messages {
		reserve(msg.Content)
		for _, tc := range msg.ToolCalls {
			reserve(tc.Args)
		}
	}

	global := &Mapping{values: make(map[string]string)}
	var mapping *Mapping
	process := func(text string, isJSON bool) (string, error) {
		insp, err := proc.Inspect(ctx, gobellim.PrincipalFromContext(ctx), DirectionInput, text)
		if err != nil {
			return "", err
		}
		switch insp.Action {
		case ActionNone:
			return text, nil
		case ActionDeny, ActionEscalate:
			return "", fmt.Errorf("%w: input %s", ErrRejected, insp.Action)
		case ActionMask:
			masked := insp.Masked
			if insp.Mapping != nil && insp.Mapping.Len() > 0 {
				renamed, err := renameMappingKeys(insp.Mapping, usedTokens, maxIndex)
				if err != nil {
					return "", err
				}
				for _, oldKey := range sortedMappingKeys(renamed) {
					newKey := renamed[oldKey]
					if oldKey != newKey {
						masked = strings.ReplaceAll(masked, oldKey, newKey)
					}
					global.values[newKey] = insp.Mapping.values[oldKey]
				}
				mapping = global
			}
			if isJSON && json.Valid([]byte(text)) && !json.Valid([]byte(masked)) {
				return "", fmt.Errorf("detect: masking broke JSON tool arguments")
			}
			return masked, nil
		default:
			return "", fmt.Errorf("detect: detector returned unknown action %d", uint8(insp.Action))
		}
	}

	for i := range out.Messages {
		msg := &out.Messages[i]
		masked, err := process(msg.Content, false)
		if err != nil {
			return gobellim.Request{}, nil, err
		}
		msg.Content = masked
		for j := range msg.ToolCalls {
			maskedArgs, err := process(msg.ToolCalls[j].Args, true)
			if err != nil {
				return gobellim.Request{}, nil, err
			}
			msg.ToolCalls[j].Args = maskedArgs
		}
	}
	return out, mapping, nil
}

func renameMappingKeys(m *Mapping, used map[string]bool, maxIndex map[string]int) (map[string]string, error) {
	oldKeys := make([]string, 0, len(m.values))
	reservedOld := make(map[string]bool, len(m.values))
	for old := range m.values {
		oldKeys = append(oldKeys, old)
		reservedOld[old] = true
	}
	sort.Strings(oldKeys)
	for _, old := range oldKeys {
		typ, index, ok := parsePlaceholderToken(old)
		if !ok {
			return nil, fmt.Errorf("detect: mapping key %q is not a placeholder token", old)
		}
		if index > maxIndex[typ] {
			maxIndex[typ] = index
		}
	}
	renamed := make(map[string]string, len(oldKeys))
	for _, old := range oldKeys {
		if !used[old] {
			renamed[old] = old
			used[old] = true
			continue
		}
		typ, _, _ := parsePlaceholderToken(old)
		next := maxIndex[typ] + 1
		if next > maxPlaceholderIndex {
			return nil, fmt.Errorf("detect: placeholder index limit reached for %s", typ)
		}
		for {
			candidate := formatPlaceholder(typ, next)
			if !used[candidate] && !reservedOld[candidate] {
				renamed[old] = candidate
				used[candidate] = true
				maxIndex[typ] = next
				break
			}
			next++
		}
	}
	return renamed, nil
}

func sortedMappingKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func restoreResponse(resp gobellim.Response, mapping *Mapping) gobellim.Response {
	if mapping == nil || mapping.Len() == 0 {
		return resp
	}
	resp.Message.Content = mapping.Restore(resp.Message.Content)
	if len(resp.Message.ToolCalls) > 0 {
		calls := make([]gobellim.ToolCall, len(resp.Message.ToolCalls))
		copy(calls, resp.Message.ToolCalls)
		for i := range calls {
			calls[i].Args = mapping.RestoreJSON(calls[i].Args)
		}
		resp.Message.ToolCalls = calls
	}
	return resp
}

func inspectOutput(ctx context.Context, proc *Processor, resp gobellim.Response) (gobellim.Response, error) {
	if len(proc.output) == 0 {
		return resp, nil
	}
	content, err := inspectOutputField(ctx, proc, resp.Message.Content)
	if err != nil {
		return gobellim.Response{}, err
	}
	resp.Message.Content = content
	if len(resp.Message.ToolCalls) > 0 {
		calls := make([]gobellim.ToolCall, len(resp.Message.ToolCalls))
		copy(calls, resp.Message.ToolCalls)
		for i := range calls {
			args, err := inspectOutputField(ctx, proc, calls[i].Args)
			if err != nil {
				return gobellim.Response{}, err
			}
			calls[i].Args = args
		}
		resp.Message.ToolCalls = calls
	}
	return resp, nil
}

func inspectOutputField(ctx context.Context, proc *Processor, text string) (string, error) {
	insp, err := proc.Inspect(ctx, gobellim.PrincipalFromContext(ctx), DirectionOutput, text)
	if err != nil {
		return "", err
	}
	switch insp.Action {
	case ActionNone:
		return text, nil
	case ActionMask:
		return insp.Masked, nil
	case ActionDeny, ActionEscalate:
		return "", fmt.Errorf("%w: output %s", ErrRejected, insp.Action)
	default:
		return "", fmt.Errorf("detect: detector returned unknown action %d", uint8(insp.Action))
	}
}

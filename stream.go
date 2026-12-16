package gobellim

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// StreamUpdateKind identifies one kind of update in a model stream.
type StreamUpdateKind string

const (
	// StreamTextDelta carries a chunk of assistant text in Text.
	StreamTextDelta StreamUpdateKind = "text_delta"
	// StreamToolCallStart opens a tool call. ToolCallIndex identifies it for
	// later argument deltas and the end update; ToolCallID and ToolName name it.
	StreamToolCallStart StreamUpdateKind = "tool_call_start"
	// StreamToolCallArgs appends ArgsDelta to the tool call at ToolCallIndex.
	StreamToolCallArgs StreamUpdateKind = "tool_call_args"
	// StreamToolCallEnd closes the tool call at ToolCallIndex. A tool call
	// without a matching end before the stream completes is never assembled.
	StreamToolCallEnd StreamUpdateKind = "tool_call_end"
	// StreamUsage reports token usage for the model call in Usage.
	StreamUsage StreamUpdateKind = "usage"
	// StreamDone marks a completed stream. FinishReason and Model carry the
	// provider's stop reason and model name when present.
	StreamDone StreamUpdateKind = "done"
)

// StreamUpdate is one update from a streaming model. A single concrete shape
// covers text, tool calls, usage and completion; fields that do not apply to a
// Kind are zero.
type StreamUpdate struct {
	Kind          StreamUpdateKind
	Text          string
	ToolCallIndex int
	ToolCallID    string
	ToolName      string
	ArgsDelta     string
	Usage         Usage
	FinishReason  FinishReason
	Model         string
}

type streamedCall struct {
	id    string
	name  string
	args  strings.Builder
	ended bool
}

// streamResponse consumes one model call for RunStream. A StreamingModel is
// streamed and assembled; any other Model is called through Chat and its reply
// is replayed as the same update sequence.
func (t *Task[In, Out]) streamResponse(ctx context.Context, req Request, emit func(StreamUpdate) error) (Response, error) {
	sm, ok := t.engine.model.(StreamingModel)
	if !ok {
		return t.chatAsStream(ctx, req, emit)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	seq := sm.Stream(streamCtx, req)
	if seq == nil {
		return Response{}, fmt.Errorf("gobellim: model stream: nil sequence")
	}

	var (
		text     strings.Builder
		calls    = make(map[int]*streamedCall)
		ids      = make(map[string]int)
		usage    Usage
		finish   FinishReason
		model    string
		done     bool
		outBytes int
	)

	for upd, serr := range seq {
		if serr != nil {
			cancel()
			return Response{}, fmt.Errorf("gobellim: model: %w", serr)
		}
		if cerr := ctx.Err(); cerr != nil {
			cancel()
			return Response{}, cerr
		}
		if done {
			cancel()
			return Response{}, fmt.Errorf("gobellim: model stream: update %q after completion", upd.Kind)
		}
		switch upd.Kind {
		case StreamTextDelta:
			n := len(upd.Text)
			if outBytes+n > t.limits.MaxOutputBytes {
				cancel()
				return Response{}, fmt.Errorf("%w: model output is %d bytes, cap is %d", ErrBudget, outBytes+n, t.limits.MaxOutputBytes)
			}
			outBytes += n
			text.WriteString(upd.Text)

		case StreamToolCallStart:
			if upd.ToolCallIndex < 0 {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: negative tool call index %d", upd.ToolCallIndex)
			}
			if upd.ToolCallID == "" || upd.ToolName == "" {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: tool call %d is missing id or name", upd.ToolCallIndex)
			}
			if _, dup := calls[upd.ToolCallIndex]; dup {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: duplicate tool call index %d", upd.ToolCallIndex)
			}
			if _, dup := ids[upd.ToolCallID]; dup {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: duplicate tool call id %q", upd.ToolCallID)
			}
			if len(calls)+1 > t.limits.MaxToolCalls {
				cancel()
				return Response{}, fmt.Errorf("%w: %d tool calls, cap is %d", ErrMaxSteps, len(calls)+1, t.limits.MaxToolCalls)
			}
			ids[upd.ToolCallID] = upd.ToolCallIndex
			calls[upd.ToolCallIndex] = &streamedCall{id: upd.ToolCallID, name: upd.ToolName}

		case StreamToolCallArgs:
			tc, ok := calls[upd.ToolCallIndex]
			if !ok || tc == nil {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: arguments for unstarted tool call %d", upd.ToolCallIndex)
			}
			if tc.ended {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: arguments after end for tool call %d", upd.ToolCallIndex)
			}
			n := len(upd.ArgsDelta)
			if outBytes+n > t.limits.MaxOutputBytes {
				cancel()
				return Response{}, fmt.Errorf("%w: model output is %d bytes, cap is %d", ErrBudget, outBytes+n, t.limits.MaxOutputBytes)
			}
			outBytes += n
			tc.args.WriteString(upd.ArgsDelta)

		case StreamToolCallEnd:
			tc, ok := calls[upd.ToolCallIndex]
			if !ok || tc == nil {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: end for unstarted tool call %d", upd.ToolCallIndex)
			}
			if tc.ended {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: duplicate end for tool call %d", upd.ToolCallIndex)
			}
			if upd.ToolCallID != "" && upd.ToolCallID != tc.id {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: end id %q does not match tool call %d", upd.ToolCallID, upd.ToolCallIndex)
			}
			if upd.ToolName != "" && upd.ToolName != tc.name {
				cancel()
				return Response{}, fmt.Errorf("gobellim: model stream: end name %q does not match tool call %d", upd.ToolName, upd.ToolCallIndex)
			}
			tc.ended = true

		case StreamUsage:
			usage = upd.Usage

		case StreamDone:
			done = true
			finish = upd.FinishReason
			if upd.Model != "" {
				model = upd.Model
			}
			if upd.Usage != (Usage{}) {
				usage = upd.Usage
			}

		default:
			cancel()
			return Response{}, fmt.Errorf("gobellim: model stream: unknown update kind %q", upd.Kind)
		}

		if emit != nil {
			if err := emit(upd); err != nil {
				cancel()
				return Response{}, fmt.Errorf("gobellim: stream update: %w", err)
			}
		}
	}
	if cerr := ctx.Err(); cerr != nil {
		return Response{}, cerr
	}
	if !done {
		return Response{}, fmt.Errorf("gobellim: model stream: ended without completion")
	}

	indices := make([]int, 0, len(calls))
	for idx := range calls {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	toolCalls := make([]ToolCall, 0, len(indices))
	for _, idx := range indices {
		tc := calls[idx]
		if !tc.ended {
			return Response{}, fmt.Errorf("gobellim: model stream: incomplete tool call %d %q", idx, tc.name)
		}
		toolCalls = append(toolCalls, ToolCall{ID: tc.id, Name: tc.name, Args: tc.args.String()})
	}
	if finish == FinishLength && len(toolCalls) > 0 {
		return Response{}, fmt.Errorf("%w: model output was truncated by the token limit", ErrBudget)
	}
	if finish == FinishToolCalls && len(toolCalls) == 0 {
		return Response{}, fmt.Errorf("gobellim: model stream: finish_reason %q without tool calls", FinishToolCalls)
	}
	if finish == "" {
		if len(toolCalls) > 0 {
			finish = FinishToolCalls
		} else {
			finish = FinishStop
		}
	}
	return Response{
		Message:      Message{Role: RoleAssistant, Content: text.String(), ToolCalls: toolCalls},
		Usage:        usage,
		Model:        model,
		FinishReason: finish,
	}, nil
}

// chatAsStream replays a non-streaming Chat reply as the same update shape a
// StreamingModel would produce, so a consumer sees one sequence either way.
func (t *Task[In, Out]) chatAsStream(ctx context.Context, req Request, emit func(StreamUpdate) error) (Response, error) {
	resp, err := t.engine.model.Chat(ctx, req)
	if err != nil {
		return Response{}, fmt.Errorf("gobellim: model: %w", err)
	}
	if emit == nil {
		return resp, nil
	}
	send := func(upd StreamUpdate) error {
		if err := emit(upd); err != nil {
			return fmt.Errorf("gobellim: stream update: %w", err)
		}
		return nil
	}
	outBytes := 0
	if resp.Message.Content != "" {
		n := len(resp.Message.Content)
		if outBytes+n > t.limits.MaxOutputBytes {
			return Response{}, fmt.Errorf("%w: model output is %d bytes, cap is %d", ErrBudget, outBytes+n, t.limits.MaxOutputBytes)
		}
		outBytes += n
		if err := send(StreamUpdate{Kind: StreamTextDelta, Text: resp.Message.Content}); err != nil {
			return Response{}, err
		}
	}
	for i, tc := range resp.Message.ToolCalls {
		if err := send(StreamUpdate{
			Kind:          StreamToolCallStart,
			ToolCallIndex: i,
			ToolCallID:    tc.ID,
			ToolName:      tc.Name,
		}); err != nil {
			return Response{}, err
		}
		if tc.Args != "" {
			n := len(tc.Args)
			if outBytes+n > t.limits.MaxOutputBytes {
				return Response{}, fmt.Errorf("%w: model output is %d bytes, cap is %d", ErrBudget, outBytes+n, t.limits.MaxOutputBytes)
			}
			outBytes += n
			if err := send(StreamUpdate{
				Kind:          StreamToolCallArgs,
				ToolCallIndex: i,
				ToolCallID:    tc.ID,
				ToolName:      tc.Name,
				ArgsDelta:     tc.Args,
			}); err != nil {
				return Response{}, err
			}
		}
		if err := send(StreamUpdate{
			Kind:          StreamToolCallEnd,
			ToolCallIndex: i,
			ToolCallID:    tc.ID,
			ToolName:      tc.Name,
		}); err != nil {
			return Response{}, err
		}
	}
	if err := send(StreamUpdate{Kind: StreamUsage, Usage: resp.Usage}); err != nil {
		return Response{}, err
	}
	if err := send(StreamUpdate{
		Kind:         StreamDone,
		Usage:        resp.Usage,
		FinishReason: resp.FinishReason,
		Model:        resp.Model,
	}); err != nil {
		return Response{}, err
	}
	return resp, nil
}

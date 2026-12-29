package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"sort"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const (
	// maxSSELineBytes bounds one SSE line; a single chunk line is normally a
	// few hundred bytes, and an unbounded scanner could be driven to allocate
	// arbitrarily.
	maxSSELineBytes = 1 << 20
	// maxStreamBytes bounds the whole SSE body independently of line length.
	maxStreamBytes = 8 << 20
)

var (
	_ gobellim.StreamingModel = (*Model)(nil)
	// errStreamStopped signals that the sequence consumer stopped ranging. It
	// is internal control flow and is never yielded as an error.
	errStreamStopped = errors.New("openai: stream stopped")
	errStreamTooBig  = errors.New("openai: stream too large")
)

// Stream sends a chat completions request with stream=true and parses the SSE
// response into gobellim.StreamUpdate values. Every successful stream emits
// one StreamDone last; a provider failure, malformed stream or missing [DONE]
// yields an error and stops without emitting StreamDone.
func (m *Model) Stream(ctx context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		err := m.stream(ctx, req, yield)
		if err == nil || errors.Is(err, errStreamStopped) {
			return
		}
		yield(gobellim.StreamUpdate{}, err)
	}
}

func (m *Model) stream(ctx context.Context, req gobellim.Request, yield func(gobellim.StreamUpdate, error) bool) error {
	if ctx == nil {
		return errors.New("openai: nil context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("openai: stream: %w", err)
	}
	if len(req.Messages) == 0 {
		return errors.New("openai: request has no messages")
	}
	body, err := m.encodeStream(req)
	if err != nil {
		return err
	}

	rctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(rctx, http.MethodPost, m.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("openai: build request: %w", err)
	}
	if m.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+m.cfg.APIKey)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := m.client.Do(httpReq)
	if err != nil {
		if ctxErr := rctx.Err(); ctxErr != nil {
			return fmt.Errorf("openai: stream: %w", ctxErr)
		}
		return fmt.Errorf("openai: stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The body may echo the prompt or a secret; report only the status.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
		return fmt.Errorf("openai: stream returned HTTP %d", resp.StatusCode)
	}

	state := &streamState{
		yield: yield,
		calls: make(map[int]*streamCall),
		ids:   make(map[string]int),
		model: m.cfg.Model,
	}
	scanner := bufio.NewScanner(&streamLimitReader{r: resp.Body, limit: maxStreamBytes})
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
	var (
		event     string
		dataLines []string
	)
	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			event = ""
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		eventName := event
		event, dataLines = "", nil
		if eventName == "error" {
			return false, errors.New("openai: provider stream error")
		}
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			return true, state.emitDone()
		}
		if err := state.handleChunk([]byte(payload)); err != nil {
			return false, err
		}
		return false, nil
	}
	for scanner.Scan() {
		if ctxErr := rctx.Err(); ctxErr != nil {
			return fmt.Errorf("openai: stream: %w", ctxErr)
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			stop, err := dispatch()
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = strings.TrimSpace(value)
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		if ctxErr := rctx.Err(); ctxErr != nil {
			return fmt.Errorf("openai: stream: %w", ctxErr)
		}
		if errors.Is(err, errStreamTooBig) {
			return fmt.Errorf("openai: stream exceeds %d bytes", maxStreamBytes)
		}
		return fmt.Errorf("openai: read stream: %w", err)
	}
	if ctxErr := rctx.Err(); ctxErr != nil {
		return fmt.Errorf("openai: stream: %w", ctxErr)
	}
	if len(dataLines) > 0 {
		stop, err := dispatch()
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	if ctxErr := rctx.Err(); ctxErr != nil {
		return fmt.Errorf("openai: stream: %w", ctxErr)
	}
	return errors.New("openai: stream ended without completion")
}

// streamLimitReader counts consumed bytes and returns errStreamTooBig once
// more than limit bytes have been read, while allowing EOF at exactly limit.
type streamLimitReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (l *streamLimitReader) Read(p []byte) (int, error) {
	if l.n > l.limit {
		return 0, errStreamTooBig
	}
	maxRead := l.limit + 1 - l.n
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
	}
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.limit {
		return n, errStreamTooBig
	}
	return n, err
}

type streamCall struct {
	id          string
	name        string
	started     bool
	ended       bool
	pendingArgs strings.Builder
}

type streamState struct {
	yield        func(gobellim.StreamUpdate, error) bool
	calls        map[int]*streamCall
	ids          map[string]int
	model        string
	finishReason string
	usage        gobellim.Usage
	startedCalls int
}

func (s *streamState) send(update gobellim.StreamUpdate) error {
	if !s.yield(update, nil) {
		return errStreamStopped
	}
	return nil
}

func (s *streamState) handleChunk(data []byte) error {
	var chunk streamChunk
	if err := json.Unmarshal(data, &chunk); err != nil {
		return errors.New("openai: decode stream chunk")
	}
	if isProviderError(chunk.Error, chunk.Type) {
		return errors.New("openai: provider stream error")
	}
	if chunk.Model != "" {
		s.model = chunk.Model
	}
	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]
		content, err := rawString(choice.Delta.Content)
		if err != nil {
			return errors.New("openai: stream content is not a JSON string")
		}
		if content != "" {
			if err := s.send(gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: content}); err != nil {
				return err
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			if tc.Index < 0 {
				return errors.New("openai: stream tool call has a negative index")
			}
			args, err := rawString(tc.Function.Arguments)
			if err != nil {
				return errors.New("openai: stream tool call arguments are not a JSON string")
			}
			if err := s.handleToolDelta(tc.Index, tc.ID, tc.Function.Name, args); err != nil {
				return err
			}
		}
		reason, err := rawString(choice.FinishReason)
		if err != nil {
			return errors.New("openai: stream finish_reason is not a JSON string")
		}
		if reason != "" {
			s.finishReason = reason
			if err := s.finalizeCalls(); err != nil {
				return err
			}
		}
	}
	if chunk.Usage != nil {
		usage, err := normalizeUsage(*chunk.Usage)
		if err != nil {
			return err
		}
		s.usage = usage
		if err := s.send(gobellim.StreamUpdate{Kind: gobellim.StreamUsage, Usage: usage}); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamState) handleToolDelta(index int, id, name, args string) error {
	call := s.calls[index]
	if call == nil {
		call = &streamCall{}
		s.calls[index] = call
	}
	if call.ended {
		return errors.New("openai: stream tool call update after end")
	}
	if id != "" {
		if call.id == "" {
			if other, dup := s.ids[id]; dup && other != index {
				return errors.New("openai: stream tool call id is duplicated")
			}
			call.id = id
			s.ids[id] = index
		} else if call.id != id {
			return errors.New("openai: stream tool call id changed")
		}
	}
	if name != "" {
		if call.name == "" {
			call.name = name
		} else if call.name != name {
			return errors.New("openai: stream tool call name changed")
		}
	}
	if err := s.startCall(index, call); err != nil {
		return err
	}
	if args == "" {
		return nil
	}
	if !call.started {
		call.pendingArgs.WriteString(args)
		return nil
	}
	return s.send(gobellim.StreamUpdate{
		Kind:          gobellim.StreamToolCallArgs,
		ToolCallIndex: index,
		ArgsDelta:     args,
	})
}

func (s *streamState) startCall(index int, call *streamCall) error {
	if call.started || call.id == "" || call.name == "" {
		return nil
	}
	if err := s.send(gobellim.StreamUpdate{
		Kind:          gobellim.StreamToolCallStart,
		ToolCallIndex: index,
		ToolCallID:    call.id,
		ToolName:      call.name,
	}); err != nil {
		return err
	}
	call.started = true
	s.startedCalls++
	if call.pendingArgs.Len() == 0 {
		return nil
	}
	pending := call.pendingArgs.String()
	call.pendingArgs.Reset()
	return s.send(gobellim.StreamUpdate{
		Kind:          gobellim.StreamToolCallArgs,
		ToolCallIndex: index,
		ArgsDelta:     pending,
	})
}

// finalizeCalls closes every started tool call in index order. A call that
// never received both id and name cannot be started or closed, so the stream
// fails instead of silently dropping its arguments.
func (s *streamState) finalizeCalls() error {
	indices := make([]int, 0, len(s.calls))
	for idx := range s.calls {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		call := s.calls[idx]
		if !call.started {
			return errors.New("openai: stream tool call is missing id or name")
		}
		if call.ended {
			continue
		}
		if err := s.send(gobellim.StreamUpdate{
			Kind:          gobellim.StreamToolCallEnd,
			ToolCallIndex: idx,
		}); err != nil {
			return err
		}
		call.ended = true
	}
	return nil
}

func (s *streamState) emitDone() error {
	if err := s.finalizeCalls(); err != nil {
		return err
	}
	finish := mapFinish(s.finishReason)
	switch {
	case s.finishReason == "" && s.startedCalls > 0:
		finish = gobellim.FinishToolCalls
	case s.finishReason == "":
		finish = gobellim.FinishStop
	case s.startedCalls > 0 && finish != gobellim.FinishLength:
		finish = gobellim.FinishToolCalls
	case finish == gobellim.FinishToolCalls && s.startedCalls == 0:
		finish = gobellim.FinishOther
	}
	return s.send(gobellim.StreamUpdate{
		Kind:         gobellim.StreamDone,
		FinishReason: finish,
		Model:        s.model,
		Usage:        s.usage,
	})
}

func isProviderError(raw json.RawMessage, typ string) bool {
	if strings.EqualFold(typ, "error") {
		return true
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 &&
		!bytes.Equal(trimmed, []byte("null")) &&
		!bytes.Equal(trimmed, []byte("false"))
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason json.RawMessage `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage      `json:"usage"`
	Model string          `json:"model"`
	Error json.RawMessage `json:"error"`
	Type  string          `json:"type"`
}

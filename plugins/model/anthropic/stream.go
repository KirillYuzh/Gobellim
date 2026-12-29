package anthropic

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
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const (
	maxSSELineBytes = 1 << 20
	maxStreamBytes  = 8 << 20
)

var (
	_               gobellim.StreamingModel = (*Model)(nil)
	errStreamTooBig                         = errors.New("anthropic: stream too large")
)

// Stream sends one request to the Messages API with streaming enabled and
// translates the SSE events into gobellim stream updates. It performs one HTTP
// call and never retries; provider errors yield an error and stop the sequence.
func (m *Model) Stream(ctx context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		if ctx == nil {
			yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: nil context"))
			return
		}
		if err := ctx.Err(); err != nil {
			yield(gobellim.StreamUpdate{}, err)
			return
		}
		body, err := m.encodeStream(req)
		if err != nil {
			yield(gobellim.StreamUpdate{}, err)
			return
		}
		callCtx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
		defer cancel()

		httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, m.cfg.BaseURL+"/v1/messages", bytes.NewReader(body))
		if err != nil {
			yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: build request: %w", err))
			return
		}
		httpReq.Header.Set("x-api-key", m.cfg.APIKey)
		httpReq.Header.Set("anthropic-version", m.cfg.AnthropicVersion)
		httpReq.Header.Set("content-type", "application/json")
		httpReq.Header.Set("accept", "text/event-stream")

		resp, err := m.client.Do(httpReq)
		if err != nil {
			if ctxErr := callCtx.Err(); ctxErr != nil {
				yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: stream: %w", ctxErr))
				return
			}
			yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: stream: %w", err))
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
			yield(gobellim.StreamUpdate{}, providerError(resp.StatusCode))
			return
		}
		consumeStream(callCtx, resp.Body, m.cfg.Model, yield)
	}
}

type streamUsage struct {
	InputTokens  *int `json:"input_tokens"`
	OutputTokens *int `json:"output_tokens"`
}

type streamEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Message *struct {
		Model      string       `json:"model"`
		StopReason string       `json:"stop_reason"`
		Usage      *streamUsage `json:"usage"`
	} `json:"message"`
	Usage *streamUsage `json:"usage"`
	Error *struct {
		Type string `json:"type"`
	} `json:"error"`
}

type streamBlock struct {
	kind  string
	ended bool
}

type streamState struct {
	yield func(gobellim.StreamUpdate, error) bool

	model        string
	stopReason   string
	promptTokens int
	outputTokens int
	blocks       map[int]streamBlock
	toolIDs      map[string]int
	toolUseCount int
	started      bool
	done         bool
}

func (s *streamState) usage() (gobellim.Usage, error) {
	return normalizeUsage(s.promptTokens, s.outputTokens)
}

func (s *streamState) emit(upd gobellim.StreamUpdate) bool {
	return s.yield(upd, nil)
}

func (s *streamState) handle(event string, data []byte) (bool, error) {
	var ev streamEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return false, fmt.Errorf("anthropic: malformed stream event")
	}
	if event == "" {
		event = ev.Type
	}

	switch event {
	case "message_start":
		if s.started {
			return false, fmt.Errorf("anthropic: duplicate message_start")
		}
		s.started = true
		if ev.Message == nil {
			return false, fmt.Errorf("anthropic: message_start is missing message")
		}
		if ev.Message.Model != "" {
			s.model = ev.Message.Model
		}
		if ev.Message.Usage != nil {
			if ev.Message.Usage.InputTokens != nil {
				s.promptTokens = *ev.Message.Usage.InputTokens
			}
			if ev.Message.Usage.OutputTokens != nil {
				s.outputTokens = *ev.Message.Usage.OutputTokens
			}
		}
		if ev.Message.StopReason != "" {
			s.stopReason = ev.Message.StopReason
		}
		usage, err := s.usage()
		if err != nil {
			return false, err
		}
		if !s.emit(gobellim.StreamUpdate{Kind: gobellim.StreamUsage, Usage: usage}) {
			return true, nil
		}

	case "content_block_start":
		if !s.started {
			return false, fmt.Errorf("anthropic: content block before message_start")
		}
		if ev.Index < 0 {
			return false, fmt.Errorf("anthropic: stream has negative content block index %d", ev.Index)
		}
		if _, dup := s.blocks[ev.Index]; dup {
			return false, fmt.Errorf("anthropic: stream has duplicate content block index %d", ev.Index)
		}
		if ev.ContentBlock == nil || ev.ContentBlock.Type == "" {
			return false, fmt.Errorf("anthropic: content_block_start %d is missing content_block type", ev.Index)
		}
		blockType := ev.ContentBlock.Type
		s.blocks[ev.Index] = streamBlock{kind: blockType}
		if blockType == "tool_use" {
			id, name := ev.ContentBlock.ID, ev.ContentBlock.Name
			if id == "" || name == "" {
				return false, fmt.Errorf("anthropic: stream tool_use block %d is missing id or name", ev.Index)
			}
			if other, dup := s.toolIDs[id]; dup && other != ev.Index {
				return false, fmt.Errorf("anthropic: stream has duplicate tool_use id")
			}
			s.toolIDs[id] = ev.Index
			s.toolUseCount++
			if !s.emit(gobellim.StreamUpdate{
				Kind:          gobellim.StreamToolCallStart,
				ToolCallIndex: ev.Index,
				ToolCallID:    id,
				ToolName:      name,
			}) {
				return true, nil
			}
		}

	case "content_block_delta":
		if !s.started {
			return false, fmt.Errorf("anthropic: content block before message_start")
		}
		if ev.Delta == nil {
			return false, fmt.Errorf("anthropic: stream delta event %d has no delta", ev.Index)
		}
		block, ok := s.blocks[ev.Index]
		if !ok {
			return false, fmt.Errorf("anthropic: stream delta for unstarted content block %d", ev.Index)
		}
		if block.ended {
			return false, fmt.Errorf("anthropic: stream delta for ended content block %d", ev.Index)
		}
		switch ev.Delta.Type {
		case "text_delta":
			if block.kind != "text" {
				return false, fmt.Errorf("anthropic: stream text_delta for non-text block %d", ev.Index)
			}
			if !s.emit(gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: ev.Delta.Text}) {
				return true, nil
			}
		case "input_json_delta":
			if block.kind != "tool_use" {
				return false, fmt.Errorf("anthropic: stream input_json_delta for non-tool block %d", ev.Index)
			}
			if !s.emit(gobellim.StreamUpdate{
				Kind:          gobellim.StreamToolCallArgs,
				ToolCallIndex: ev.Index,
				ArgsDelta:     ev.Delta.PartialJSON,
			}) {
				return true, nil
			}
		}

	case "content_block_stop":
		if !s.started {
			return false, fmt.Errorf("anthropic: content block before message_start")
		}
		block, ok := s.blocks[ev.Index]
		if !ok {
			return false, fmt.Errorf("anthropic: stream stop for unstarted content block %d", ev.Index)
		}
		if block.ended {
			return false, fmt.Errorf("anthropic: stream duplicate stop for content block %d", ev.Index)
		}
		block.ended = true
		s.blocks[ev.Index] = block
		if block.kind == "tool_use" {
			if !s.emit(gobellim.StreamUpdate{
				Kind:          gobellim.StreamToolCallEnd,
				ToolCallIndex: ev.Index,
			}) {
				return true, nil
			}
		}

	case "message_delta":
		if !s.started {
			return false, fmt.Errorf("anthropic: message_delta before message_start")
		}
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			s.stopReason = ev.Delta.StopReason
		}
		if ev.Usage != nil {
			if ev.Usage.InputTokens != nil {
				s.promptTokens = *ev.Usage.InputTokens
			}
			if ev.Usage.OutputTokens != nil {
				s.outputTokens = *ev.Usage.OutputTokens
			}
		}
		usage, err := s.usage()
		if err != nil {
			return false, err
		}
		if !s.emit(gobellim.StreamUpdate{Kind: gobellim.StreamUsage, Usage: usage}) {
			return true, nil
		}

	case "message_stop":
		if !s.started {
			return false, fmt.Errorf("anthropic: message_stop before message_start")
		}
		for index, block := range s.blocks {
			if block.ended {
				continue
			}
			if block.kind == "tool_use" {
				return false, fmt.Errorf("anthropic: stream ended with incomplete tool call %d", index)
			}
			return false, fmt.Errorf("anthropic: stream ended with incomplete content block %d", index)
		}
		finish := mapStopReason(s.stopReason)
		if s.toolUseCount > 0 {
			if finish != gobellim.FinishLength {
				finish = gobellim.FinishToolCalls
			}
		} else if finish == gobellim.FinishToolCalls {
			finish = gobellim.FinishOther
		}
		usage, err := s.usage()
		if err != nil {
			return false, err
		}
		s.done = true
		if !s.emit(gobellim.StreamUpdate{
			Kind:         gobellim.StreamDone,
			FinishReason: finish,
			Model:        s.model,
			Usage:        usage,
		}) {
			return true, nil
		}
		return true, nil

	case "error":
		kind := ""
		if ev.Error != nil {
			kind = sanitizeErrorType(ev.Error.Type)
		}
		if kind != "" {
			return false, fmt.Errorf("anthropic: stream error: %s", kind)
		}
		return false, fmt.Errorf("anthropic: stream error")
	}
	return false, nil
}

// sanitizeErrorType accepts only documented Anthropic error types so a
// provider-controlled value cannot smuggle text (or a secret) into an error.
func sanitizeErrorType(kind string) string {
	kind = strings.TrimSpace(kind)
	switch kind {
	case "invalid_request_error", "authentication_error", "permission_error",
		"not_found_error", "request_too_large", "rate_limit_error",
		"api_error", "overloaded_error", "billing_error", "timeout_error":
		return kind
	default:
		return ""
	}
}

// consumeStream parses the Anthropic SSE stream. A truncated stream, a
// malformed event, an open tool call or an error event yields an error and
// stops the sequence.
func consumeStream(ctx context.Context, body io.Reader, defaultModel string, yield func(gobellim.StreamUpdate, error) bool) {
	state := &streamState{
		yield:   yield,
		model:   defaultModel,
		blocks:  make(map[int]streamBlock),
		toolIDs: make(map[string]int),
	}
	scanner := bufio.NewScanner(&streamLimitReader{r: body, limit: maxStreamBytes})
	scanner.Buffer(make([]byte, 64*1024), maxSSELineBytes)

	var (
		event     string
		dataLines []string
	)
	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			event = ""
			return false, nil
		}
		data := strings.Join(dataLines, "\n")
		eventName := event
		event, dataLines = "", nil
		return state.handle(eventName, []byte(data))
	}

	for scanner.Scan() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			yield(gobellim.StreamUpdate{}, ctxErr)
			return
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			stop, err := dispatch()
			if err != nil {
				yield(gobellim.StreamUpdate{}, err)
				return
			}
			if stop {
				return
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
		if ctxErr := ctx.Err(); ctxErr != nil {
			yield(gobellim.StreamUpdate{}, ctxErr)
			return
		}
		if errors.Is(err, errStreamTooBig) {
			yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: stream exceeds %d bytes", maxStreamBytes))
			return
		}
		yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: read stream: %w", err))
		return
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		yield(gobellim.StreamUpdate{}, ctxErr)
		return
	}
	if len(dataLines) > 0 {
		stop, err := dispatch()
		if err != nil {
			yield(gobellim.StreamUpdate{}, err)
			return
		}
		if stop {
			return
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		yield(gobellim.StreamUpdate{}, ctxErr)
		return
	}
	if !state.done {
		yield(gobellim.StreamUpdate{}, fmt.Errorf("anthropic: stream ended without message_stop"))
	}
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

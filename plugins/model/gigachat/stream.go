package gigachat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

var _ gobellim.StreamingModel = (*Model)(nil)

const (
	// maxSSELine bounds one SSE line. Tool call arguments can be large, so the
	// default scanner limit is too small.
	maxSSELine = 4 << 20
	// maxStreamBytes bounds the whole SSE body independently of line length.
	maxStreamBytes = 8 << 20
)

var (
	errStreamStopped = errors.New("gigachat: stream consumer stopped")
	errStreamTooBig  = errors.New("gigachat: stream too large")
)

// Stream sends one streaming chat request and yields the parsed updates. Errors
// are yielded as the second value and end the sequence. Provider response
// bodies and tokens never appear in errors.
func (m *Model) Stream(ctx context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		if ctx == nil {
			yield(gobellim.StreamUpdate{}, fmt.Errorf("gigachat: nil context"))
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
		resp, err := m.openChat(ctx, body, "text/event-stream")
		if err != nil {
			yield(gobellim.StreamUpdate{}, err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			yield(gobellim.StreamUpdate{}, fmt.Errorf("gigachat: stream returned HTTP %d", resp.StatusCode))
			return
		}
		emit := func(update gobellim.StreamUpdate) bool {
			return yield(update, nil)
		}
		if err := m.consumeStream(ctx, resp.Body, emit); err != nil {
			yield(gobellim.StreamUpdate{}, err)
		}
	}
}

func (m *Model) consumeStream(ctx context.Context, body io.Reader, yield func(gobellim.StreamUpdate) bool) error {
	p := &streamParser{yield: yield}
	scanner := bufio.NewScanner(&streamLimitReader{r: body, limit: maxStreamBytes})
	scanner.Buffer(make([]byte, 64*1024), maxSSELine)

	var pending []string
	flush := func(force bool) error {
		if len(pending) == 0 {
			return nil
		}
		data := strings.TrimSpace(strings.Join(pending, "\n"))
		if data == "" {
			pending = nil
			return nil
		}
		if data == "[DONE]" {
			pending = nil
			p.done = true
			return nil
		}
		if !force && !json.Valid([]byte(data)) {
			// An event may span several data: lines; keep reading until it is
			// complete or a blank line ends the event.
			return nil
		}
		pending = nil
		return p.chunk(data)
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if line == "" {
			if err := flush(true); err != nil {
				if errors.Is(err, errStreamStopped) {
					return nil
				}
				return err
			}
			if p.done || p.stopped {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		value := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
		pending = append(pending, value)
		if err := flush(false); err != nil {
			if errors.Is(err, errStreamStopped) {
				return nil
			}
			return err
		}
		if p.done || p.stopped {
			break
		}
	}
	if p.stopped {
		return nil
	}
	if err := scanner.Err(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if errors.Is(err, errStreamTooBig) {
			return fmt.Errorf("gigachat: stream exceeds %d bytes", maxStreamBytes)
		}
		return fmt.Errorf("gigachat: stream: read response: %w", err)
	}
	if len(pending) > 0 {
		if err := flush(true); err != nil {
			if errors.Is(err, errStreamStopped) {
				return nil
			}
			return err
		}
	}
	if p.stopped {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if !p.done && !p.finishSet {
		return fmt.Errorf("gigachat: stream: ended without completion")
	}
	return p.finalize()
}

type streamChunk struct {
	Choices []struct {
		Delta        *streamMessage `json:"delta"`
		Message      *streamMessage `json:"message"`
		FinishReason string         `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Model string `json:"model"`
}

type streamMessage struct {
	Content      string                `json:"content"`
	FunctionCall *responseFunctionCall `json:"function_call"`
}

type streamParser struct {
	yield func(gobellim.StreamUpdate) bool

	stopped   bool
	done      bool
	model     string
	usage     gobellim.Usage
	usageSet  bool
	finishRaw string
	finishSet bool

	toolStarted bool
	toolEnded   bool
	toolID      string
	toolName    string
	pendingArgs []string
}

func (p *streamParser) emit(update gobellim.StreamUpdate) error {
	if p.stopped {
		return errStreamStopped
	}
	if !p.yield(update) {
		p.stopped = true
		return errStreamStopped
	}
	return nil
}

func (p *streamParser) emitArgs(delta string) error {
	return p.emit(gobellim.StreamUpdate{
		Kind:          gobellim.StreamToolCallArgs,
		ToolCallIndex: 0,
		ToolCallID:    p.toolID,
		ToolName:      p.toolName,
		ArgsDelta:     delta,
	})
}

func (p *streamParser) chunk(data string) error {
	var chunk streamChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return errors.New("gigachat: stream: malformed chunk")
	}
	if chunk.Model != "" {
		p.model = chunk.Model
	}
	if chunk.Usage != nil {
		usage, err := normalizeUsage(chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens, chunk.Usage.TotalTokens)
		if err != nil {
			return err
		}
		p.usage = usage
		p.usageSet = true
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]

	var content string
	var fc *responseFunctionCall
	if choice.Delta != nil {
		content = choice.Delta.Content
		fc = choice.Delta.FunctionCall
	}
	if choice.Message != nil {
		if content == "" {
			content = choice.Message.Content
		}
		if fc == nil {
			fc = choice.Message.FunctionCall
		}
	}
	if p.finishSet && (content != "" || fc != nil) {
		return fmt.Errorf("gigachat: stream: chunk after finish reason")
	}
	if content != "" {
		if err := p.emit(gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: content}); err != nil {
			return err
		}
	}
	if fc != nil {
		if err := p.functionCall(fc); err != nil {
			return err
		}
	}
	if choice.FinishReason != "" {
		p.finishRaw = choice.FinishReason
		p.finishSet = true
		if err := p.closeTool(); err != nil {
			return err
		}
	}
	return nil
}

func (p *streamParser) addName(name string) {
	switch {
	case p.toolName == "":
		p.toolName = name
	case name == p.toolName:
		// Repeated full name from a provider; ignore.
	case strings.HasPrefix(name, p.toolName):
		p.toolName = name
	case !strings.HasPrefix(p.toolName, name):
		p.toolName += name
	}
}

func (p *streamParser) startTool() error {
	p.toolStarted = true
	p.toolID = newID("call_")
	if err := p.emit(gobellim.StreamUpdate{
		Kind:          gobellim.StreamToolCallStart,
		ToolCallIndex: 0,
		ToolCallID:    p.toolID,
		ToolName:      p.toolName,
	}); err != nil {
		return err
	}
	pending := p.pendingArgs
	p.pendingArgs = nil
	for _, delta := range pending {
		if err := p.emitArgs(delta); err != nil {
			return err
		}
	}
	return nil
}

func (p *streamParser) functionCall(fc *responseFunctionCall) error {
	if p.toolEnded {
		return fmt.Errorf("gigachat: stream: function call data after tool call end")
	}
	if fc.Name != "" {
		if p.toolStarted {
			if fc.Name != p.toolName {
				return fmt.Errorf("gigachat: stream: function call name changed to %q", fc.Name)
			}
		} else {
			p.addName(fc.Name)
		}
	}
	delta := fc.argumentsDelta()
	if delta == "" {
		return nil
	}
	if p.toolStarted {
		return p.emitArgs(delta)
	}
	p.pendingArgs = append(p.pendingArgs, delta)
	if p.toolName == "" {
		return nil
	}
	return p.startTool()
}

func (p *streamParser) closeTool() error {
	if !p.toolStarted && (p.toolName != "" || len(p.pendingArgs) > 0) {
		if p.toolName == "" {
			return fmt.Errorf("gigachat: stream: function call has arguments but no name")
		}
		if err := p.startTool(); err != nil {
			return err
		}
	}
	if p.toolStarted && !p.toolEnded {
		p.toolEnded = true
		return p.emit(gobellim.StreamUpdate{
			Kind:          gobellim.StreamToolCallEnd,
			ToolCallIndex: 0,
			ToolCallID:    p.toolID,
			ToolName:      p.toolName,
		})
	}
	return nil
}

func (p *streamParser) finalize() error {
	if err := p.closeTool(); err != nil {
		return err
	}
	if p.usageSet {
		if err := p.emit(gobellim.StreamUpdate{Kind: gobellim.StreamUsage, Usage: p.usage}); err != nil {
			return err
		}
	}
	finish := mapFinish(p.finishRaw)
	if p.toolStarted && finish != gobellim.FinishLength {
		finish = gobellim.FinishToolCalls
	}
	if !p.toolStarted && finish == gobellim.FinishToolCalls {
		finish = gobellim.FinishOther
	}
	update := gobellim.StreamUpdate{
		Kind:         gobellim.StreamDone,
		FinishReason: finish,
		Model:        p.model,
	}
	if p.usageSet {
		update.Usage = p.usage
	}
	return p.emit(update)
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

// argumentsDelta returns the arguments fragment from a streaming chunk. The
// field may be a string fragment (legacy OpenAI shape) or a complete JSON
// object (current GigaChat shape).
func (fc responseFunctionCall) argumentsDelta() string {
	raw := bytes.TrimSpace(fc.Arguments)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return string(raw)
}

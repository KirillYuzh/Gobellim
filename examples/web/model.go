package main

import (
	"context"
	"encoding/json"
	"iter"
	"regexp"
	"strconv"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// mockModel is a small deterministic stand-in for a real model (-mock).
type mockModel struct{}

var (
	_ gobellim.Model          = mockModel{}
	_ gobellim.StreamingModel = mockModel{}
)

var refundCentsRE = regexp.MustCompile(`(?i)refund\s+(\d+)`)

func (m mockModel) Chat(_ context.Context, req gobellim.Request) (gobellim.Response, error) {
	if len(req.Tools) == 0 {
		return gobellim.Response{
			Message: gobellim.Message{
				Role:    gobellim.RoleAssistant,
				Content: "Gate решает, а не модель: доступ, grounding и аргументы проверяются до вызова инструмента.",
			},
			FinishReason: gobellim.FinishStop,
			Model:        "mock",
		}, nil
	}
	input := extractTaskInput(req.Messages)
	toolCalls := 0
	lastTool := ""
	for _, msg := range req.Messages {
		if msg.Role == gobellim.RoleTool {
			toolCalls++
			lastTool = msg.Content
		}
	}
	if hasTool(req.Tools, "orders.refund") {
		return triageMockResponse(input, toolCalls, lastTool), nil
	}
	return assistantMockResponse(input, toolCalls, lastTool), nil
}

// Stream replays Chat as the StreamingModel update sequence.
func (m mockModel) Stream(ctx context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		resp, err := m.Chat(ctx, req)
		if err != nil {
			yield(gobellim.StreamUpdate{}, err)
			return
		}
		for i, call := range resp.Message.ToolCalls {
			if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamToolCallStart, ToolCallIndex: i, ToolCallID: call.ID, ToolName: call.Name}, nil) {
				return
			}
			if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: i, ArgsDelta: call.Args}, nil) {
				return
			}
			if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: i, ToolCallID: call.ID, ToolName: call.Name}, nil) {
				return
			}
		}
		runes := []rune(resp.Message.Content)
		for len(runes) > 0 {
			n := 8
			if len(runes) < n {
				n = len(runes)
			}
			if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: string(runes[:n])}, nil) {
				return
			}
			runes = runes[n:]
		}
		if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamDone, FinishReason: resp.FinishReason, Model: "mock"}, nil) {
			return
		}
	}
}

func triageMockResponse(input map[string]any, toolCalls int, lastTool string) gobellim.Response {
	orderID := stringField(input, "order_id")
	if toolCalls == 0 && orderID != "" {
		return mockToolCall("orders.read", map[string]any{"order_id": orderID})
	}
	if toolCalls >= 1 && strings.Contains(lastTool, `"error"`) {
		return mockFinal(map[string]string{
			"category": "other",
			"reply":    "Заказ не прочитан, возврат не предложен.",
		})
	}
	if toolCalls == 1 && orderID != "" {
		cents := 4900
		if match := refundCentsRE.FindStringSubmatch(stringField(input, "text")); len(match) == 2 {
			if n, err := strconv.Atoi(match[1]); err == nil {
				cents = n
			}
		}
		return mockToolCall("orders.refund", map[string]any{"order_id": orderID, "cents": cents})
	}
	return mockFinal(map[string]string{
		"category": "billing",
		"reply":    "Triage completed.",
	})
}

func assistantMockResponse(input map[string]any, toolCalls int, lastTool string) gobellim.Response {
	orderID := stringField(input, "order_id")
	if toolCalls == 0 {
		if orderID != "" {
			return mockToolCall("orders.read", map[string]any{"order_id": orderID})
		}
		return mockToolCall("orders.list", map[string]any{})
	}
	if strings.Contains(lastTool, `"error"`) {
		return mockFinal(map[string]string{
			"answer": "Запрос отклонён Gate или не выполнен.",
		})
	}
	return mockFinal(map[string]string{
		"answer": "Результат: " + lastTool,
	})
}

func mockToolCall(name string, args map[string]any) gobellim.Response {
	raw, err := json.Marshal(args)
	if err != nil {
		raw = []byte(`{}`)
	}
	return gobellim.Response{
		Message: gobellim.Message{
			Role: gobellim.RoleAssistant,
			ToolCalls: []gobellim.ToolCall{{
				ID:   "call_mock",
				Name: name,
				Args: string(raw),
			}},
		},
		FinishReason: gobellim.FinishToolCalls,
		Model:        "mock",
	}
}

func mockFinal(v map[string]string) gobellim.Response {
	raw, err := json.Marshal(v)
	if err != nil {
		raw = []byte(`{}`)
	}
	return gobellim.Response{
		Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: string(raw)},
		FinishReason: gobellim.FinishStop,
		Model:        "mock",
	}
}

func hasTool(tools []gobellim.ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func extractTaskInput(messages []gobellim.Message) map[string]any {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != gobellim.RoleUser {
			continue
		}
		start := strings.Index(m.Content, "<task_input>")
		if start < 0 {
			continue
		}
		end := strings.LastIndex(m.Content, "</task_input>")
		if end < start+len("<task_input>") {
			continue
		}
		raw := strings.TrimSpace(m.Content[start+len("<task_input>") : end])
		var input map[string]any
		if err := json.Unmarshal([]byte(raw), &input); err == nil {
			return input
		}
	}
	return nil
}

func stringField(input map[string]any, key string) string {
	if input == nil {
		return ""
	}
	v, _ := input[key].(string)
	return v
}

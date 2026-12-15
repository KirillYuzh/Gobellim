package main

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// mockModel is a small deterministic stand-in for a real model. It inspects
// the task input and available tools, then requests the same tool calls a
// competent model would make for the demo scenarios. It never touches network.
type mockModel struct{}

var _ gobellim.Model = mockModel{}

func newMockModel() gobellim.Model { return mockModel{} }

var refundCentsRE = regexp.MustCompile(`(?i)refund\s+(\d+)`)

func (mockModel) Chat(_ context.Context, req gobellim.Request) (gobellim.Response, error) {
	input := extractTaskInput(req.Messages)
	toolCalls := 0
	lastTool := ""
	for _, m := range req.Messages {
		if m.Role == gobellim.RoleTool {
			toolCalls++
			lastTool = m.Content
		}
	}
	if hasTool(req.Tools, "orders.refund") {
		return triageMockResponse(input, toolCalls, lastTool), nil
	}
	return assistantMockResponse(input, toolCalls, lastTool), nil
}

func triageMockResponse(input map[string]any, toolCalls int, lastTool string) gobellim.Response {
	orderID := stringField(input, "order_id")
	if toolCalls == 0 && orderID != "" {
		return mockToolCall("orders.read", map[string]any{"order_id": orderID})
	}
	if toolCalls >= 1 && strings.Contains(lastTool, `"error"`) {
		return mockFinal(map[string]string{
			"category": "other",
			"reply":    "Could not read the order; no refund was proposed.",
		})
	}
	if toolCalls == 1 && orderID != "" {
		cents := 5000
		if match := refundCentsRE.FindStringSubmatch(stringField(input, "text")); len(match) == 2 {
			if n, err := strconv.Atoi(match[1]); err == nil {
				cents = n
			}
		}
		return mockToolCall("orders.refund", map[string]any{
			"order_id": orderID,
			"cents":    cents,
		})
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
			"answer": "The request was denied by the Gate or failed.",
		})
	}
	return mockFinal(map[string]string{
		"answer": "Result: " + lastTool,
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
		end := strings.Index(m.Content, "</task_input>")
		if start < 0 || end < 0 || end <= start {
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

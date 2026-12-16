package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type testArgs struct {
	ID string `gobellim:"required"`
}

type testResult struct {
	Value string
}

func newToolServer(t *testing.T, result any, mutate func(*Config)) (*Client, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server, _ := standardServer(t, func(in rpcIn) serverResponse {
		if in.Method != "tools/call" {
			t.Errorf("unexpected method %q", in.Method)
			return serverResponse{status: 400}
		}
		calls.Add(1)
		return jsonResponse(in.ID, result)
	})
	return newTestClient(t, server.URL, mutate), &calls
}

func baseToolConfig(client *Client) ToolConfig[testArgs, testResult] {
	return ToolConfig[testArgs, testResult]{
		Client: client,
		Tool: Tool{
			Name:         "remote.echo",
			Description:  "server description",
			InputSchema:  json.RawMessage(`{"type":"object"}`),
			Annotations:  json.RawMessage(`{"readOnlyHint":true,"destructiveHint":false}`),
			OutputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Operation:  gobellim.Read,
		Permission: "remote:echo",
		Target: func(p gobellim.Principal, a testArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: a.ID, TenantID: p.Tenant}
		},
	}
}

func TestNewToolValidation(t *testing.T) {
	client, _ := newToolServer(t, map[string]any{"content": []map[string]any{{"type": "text", "text": `{"Value":"ok"}`}}}, nil)

	cases := []struct {
		name    string
		mutate  func(cfg *ToolConfig[testArgs, testResult])
		wantErr error
	}{
		{"nil client", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Client = nil }, ErrInvalidConfig},
		{"empty name", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Tool.Name = "" }, ErrInvalidConfig},
		{"blank name", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Tool.Name = "   " }, ErrInvalidConfig},
		{"unknown operation", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Operation = gobellim.OperationUnknown }, ErrInvalidConfig},
		{"invalid operation", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Operation = gobellim.Operation(99) }, ErrInvalidConfig},
		{"empty permission", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Permission = "" }, ErrInvalidConfig},
		{"blank permission", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Permission = "  " }, ErrInvalidConfig},
		{"read without target", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Operation = gobellim.Read; cfg.Target = nil }, ErrInvalidConfig},
		{"write without target", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Operation = gobellim.Write; cfg.Target = nil }, ErrInvalidConfig},
		{"send without target", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Operation = gobellim.Send; cfg.Target = nil }, ErrInvalidConfig},
		{"delete without target", func(cfg *ToolConfig[testArgs, testResult]) { cfg.Operation = gobellim.Delete; cfg.Target = nil }, ErrInvalidConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseToolConfig(client)
			tc.mutate(&cfg)
			if _, err := NewTool(cfg); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}

	t.Run("compute needs no target", func(t *testing.T) {
		cfg := baseToolConfig(client)
		cfg.Operation = gobellim.OperationCompute
		cfg.Target = nil
		tool, err := NewTool(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if tool.Operation != gobellim.OperationCompute {
			t.Fatalf("operation = %v", tool.Operation)
		}
	})

	t.Run("description override and annotations ignored", func(t *testing.T) {
		cfg := baseToolConfig(client)
		cfg.Operation = gobellim.Write
		cfg.Description = "application description"
		cfg.Tool.Annotations = json.RawMessage(`{"readOnlyHint":true}`)
		tool, err := NewTool(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if tool.Description != "application description" {
			t.Fatalf("description = %q", tool.Description)
		}
		if tool.Operation != gobellim.Write {
			t.Fatalf("annotation changed operation: %v", tool.Operation)
		}

		cfg = baseToolConfig(client)
		tool, err = NewTool(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if tool.Description != "server description" {
			t.Fatalf("fallback description = %q", tool.Description)
		}
		if tool.Operation != gobellim.Read {
			t.Fatalf("annotation changed operation: %v", tool.Operation)
		}
	})

	t.Run("schema budget", func(t *testing.T) {
		small, _ := newToolServer(t, nil, func(cfg *Config) { cfg.MaxSchemaBytes = 4 })
		cfg := baseToolConfig(small)
		if _, err := NewTool(cfg); !errors.Is(err, ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
	})
}

func TestNewToolGateEscalatesWriteIgnoringAnnotations(t *testing.T) {
	client, calls := newToolServer(t, map[string]any{
		"content": []map[string]any{{"type": "text", "text": `{"Value":"executed"}`}},
	}, nil)
	cfg := baseToolConfig(client)
	cfg.Operation = gobellim.Write
	cfg.Tool.Annotations = json.RawMessage(`{"readOnlyHint":true,"destructiveHint":false}`)
	tool, err := NewTool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if tool.Operation != gobellim.Write {
		t.Fatalf("operation = %v, want write", tool.Operation)
	}

	model := testkit.NewFakeModel(testkit.Call("remote.echo", map[string]string{"ID": "A-1"}))
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[struct{}, struct{ Reply string }](engine, gobellim.TaskConfig{
		Name:        "mcp.gate",
		Instruction: "call the tool",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskApprovalRequired || res.Pending == nil {
		t.Fatalf("status = %v, pending = %v, calls = %+v", res.Status, res.Pending, res.ToolCalls)
	}
	if calls.Load() != 0 {
		t.Fatalf("MCP tool executed %d times without approval", calls.Load())
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Escalate {
		t.Fatalf("tool calls = %+v, want one escalation", res.ToolCalls)
	}
}

func TestNewToolGateDeniesForeignTenant(t *testing.T) {
	client, calls := newToolServer(t, map[string]any{
		"content": []map[string]any{{"type": "text", "text": `{"Value":"leaked"}`}},
	}, nil)
	cfg := baseToolConfig(client)
	cfg.Operation = gobellim.Read
	cfg.Target = func(p gobellim.Principal, a testArgs) gobellim.Resource {
		return gobellim.Resource{Type: "item", ID: a.ID, TenantID: "other-tenant"}
	}
	tool, err := NewTool(cfg)
	if err != nil {
		t.Fatal(err)
	}

	model := testkit.NewFakeModel(
		testkit.Call("remote.echo", map[string]string{"ID": "i-1"}),
		testkit.Reply(`{"Reply":"ok"}`),
	)
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[struct{}, struct{ Reply string }](engine, gobellim.TaskConfig{
		Name:        "mcp.tenant",
		Instruction: "call the tool",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Denied != 1 {
		t.Fatalf("denied = %d, want 1; calls = %+v", res.Denied, res.ToolCalls)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny {
		t.Fatalf("tool calls = %+v, want one deny", res.ToolCalls)
	}
	if calls.Load() != 0 {
		t.Fatalf("MCP tool executed %d times for a foreign tenant", calls.Load())
	}
}

func TestToolDecode(t *testing.T) {
	textJSON := `{"Value":"from-text"}`
	cases := []struct {
		name    string
		result  any
		want    testResult
		wantErr error
	}{
		{
			name: "structured content takes precedence",
			result: map[string]any{
				"content":           []map[string]any{{"type": "text", "text": textJSON}},
				"structuredContent": map[string]any{"Value": "from-structured"},
			},
			want: testResult{Value: "from-structured"},
		},
		{
			name: "single text block fallback",
			result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": textJSON}},
			},
			want: testResult{Value: "from-text"},
		},
		{
			name: "multiple text blocks",
			result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": textJSON},
					{"type": "text", "text": `{"Value":"second"}`},
				},
			},
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "no content",
			result:  map[string]any{},
			wantErr: ErrInvalidResponse,
		},
		{
			name: "invalid text json",
			result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": "not-json"}},
			},
			wantErr: ErrInvalidResponse,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, calls := newToolServer(t, tc.result, nil)
			tool, err := NewTool(baseToolConfig(client))
			if err != nil {
				t.Fatal(err)
			}
			got, err := tool.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, testArgs{ID: "i-1"})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got != tc.want {
					t.Fatalf("result = %+v, want %+v", got, tc.want)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
		})
	}

	t.Run("custom decode overrides", func(t *testing.T) {
		client, _ := newToolServer(t, map[string]any{
			"content":           []map[string]any{{"type": "text", "text": "custom-value"}},
			"structuredContent": map[string]any{"Value": "ignored"},
		}, nil)
		cfg := baseToolConfig(client)
		cfg.Decode = func(res CallResult) (testResult, error) {
			if len(res.Content) == 0 {
				return testResult{}, errors.New("no content")
			}
			return testResult{Value: res.Content[0].Text}, nil
		}
		tool, err := NewTool(cfg)
		if err != nil {
			t.Fatal(err)
		}
		got, err := tool.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, testArgs{ID: "i-1"})
		if err != nil {
			t.Fatal(err)
		}
		if got.Value != "custom-value" {
			t.Fatalf("value = %q", got.Value)
		}
	})
}

func TestToolIsErrorDoesNotLeakServerText(t *testing.T) {
	client, calls := newToolServer(t, map[string]any{
		"content": []map[string]any{{"type": "text", "text": "SERVER-SECRET-TEXT"}},
		"isError": true,
	}, nil)
	tool, err := NewTool(baseToolConfig(client))
	if err != nil {
		t.Fatal(err)
	}
	_, err = tool.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, testArgs{ID: "i-1"})
	if err == nil {
		t.Fatal("want an error for an isError result")
	}
	if strings.Contains(err.Error(), "SERVER-SECRET-TEXT") {
		t.Fatalf("error leaked server text: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

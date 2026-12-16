package mcp

import (
	"encoding/json"
	"testing"

	"github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

func TestToolContract(t *testing.T) {
	client, err := New(Config{Endpoint: "https://example.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	tool, err := NewTool[testArgs, testResult](ToolConfig[testArgs, testResult]{
		Client: client,
		Tool: Tool{
			Name:        "contract.tool",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Operation:  gobellim.Read,
		Permission: "contract:read",
		Target: func(p gobellim.Principal, a testArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: a.ID, TenantID: p.Tenant}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	contract.CheckTool(t, tool)
}

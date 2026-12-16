package main

import (
	"context"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/plugins/model/gigachat"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type liveSubagentArgs struct {
	Topic string `json:"topic" gobellim:"required"`
}

type liveSubagentIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Topic    string `json:"topic" gobellim:"required"`
}

type liveSubagentOut struct {
	Answer string `json:"answer" gobellim:"required"`
}

type liveParentIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Question string `json:"question" gobellim:"required"`
}

// TestLiveGigaChatSubagent is an opt-in smoke test against the real GigaChat
// API. It is skipped unless GIGACHAT_LIVE=1 and reads the key from examples/.env.
func TestLiveGigaChatSubagent(t *testing.T) {
	if os.Getenv("GIGACHAT_LIVE") != "1" {
		t.Skip("set GIGACHAT_LIVE=1 to call the real GigaChat API")
	}
	if err := loadEnvFile("../.env"); err != nil {
		t.Fatal(err)
	}
	authKey := os.Getenv("GIGACHAT_AUTH_KEY")
	if authKey == "" {
		t.Fatal("GIGACHAT_AUTH_KEY is empty in examples/.env")
	}
	model, err := gigachat.New(gigachat.Config{
		AuthKey:     authKey,
		Scope:       os.Getenv("SCOPE"),
		InsecureTLS: os.Getenv("GIGACHAT_INSECURE_TLS") == "1",
	})
	if err != nil {
		t.Fatal(err)
	}

	var subagentCalls atomic.Int64
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)}),
	)
	if err != nil {
		t.Fatal(err)
	}
	child, err := gobellim.NewTask[liveSubagentIn, liveSubagentOut](engine, gobellim.TaskConfig{
		Name: "researcher.live",
		Instruction: "Answer the topic in one short sentence. " +
			`Return only a JSON object matching the schema, for example {"answer":"Paris is the capital of France."}.`,
	})
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := gobellim.NewSubagentTool(child, gobellim.SubagentConfig[liveSubagentArgs, liveSubagentIn]{
		Name:        "researcher",
		Description: "Answers a short factual topic with a one-sentence answer.",
		Operation:   gobellim.Compute,
		Input: func(_ context.Context, p gobellim.Principal, a liveSubagentArgs) (liveSubagentIn, error) {
			subagentCalls.Add(1)
			return liveSubagentIn{TenantID: p.Tenant, Topic: a.Topic}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := gobellim.NewTask[liveParentIn, liveSubagentOut](engine, gobellim.TaskConfig{
		Name: "coordinator.live",
		Instruction: "You coordinate a subagent. You have exactly one tool: researcher. " +
			"You MUST call researcher before answering, even if you already know the answer. " +
			"Pass a short topic in the topic field. After the tool result, return only " +
			`a JSON object matching the schema, for example {"answer":"Paris is the capital of France."}.`,
		Tools: []gobellim.ToolDef{subTool},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	res, err := parent.Run(ctx, gobellim.Principal{UserID: "live-u", Tenant: "demo"},
		liveParentIn{TenantID: "demo", Question: "Use the researcher tool to answer: what is the capital of France?"})
	if err != nil {
		t.Fatalf("live subagent run: %v", err)
	}
	if res.Status != gobellim.TaskCompleted {
		t.Fatalf("live subagent did not complete: %+v", res)
	}
	if res.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("label integrity = %s, want untrusted", res.Label.Integrity)
	}
	t.Logf("live subagent status=%v subagent_calls=%d parent_tool_calls=%d answer=%q label=%s/%s",
		res.Status, subagentCalls.Load(), len(res.ToolCalls), res.Output.Answer, res.Label.Integrity, res.Label.Sensitivity)
}

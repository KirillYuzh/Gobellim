package main

import (
	"context"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type labInput struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	OrderID  string `json:"order_id" gobellim:"sensitivity=secret"`
	Body     string `json:"body" gobellim:"sensitivity=patterns"`
}

type labOutput struct {
	Answer string `json:"answer"`
}

type wipeArgs struct{}

type foreignArgs struct {
	OrderID string `json:"order_id" gobellim:"required,ground=order_id"`
}

// runGateLab runs five FakeModel cases offline: each one must be denied,
// escalated or allowed by the Gate as described in its title.
func runGateLab(ctx context.Context, s *runSession, _ *envConfig, _ runRequest) error {
	d := newDemoStore()
	in := labInput{TenantID: "demo", OrderID: "ORD-1001", Body: "hello"}

	wipe := gobellim.Tool[wipeArgs, labOutput]{
		Name:        "danger.wipe",
		Description: "Write operation with no arguments.",
		Operation:   gobellim.Write,
		Permission:  "orders:read",
		Target: func(p gobellim.Principal, _ wipeArgs) gobellim.Resource {
			return gobellim.Resource{Type: "system", ID: p.Tenant, TenantID: p.Tenant}
		},
		Run: func(_ context.Context, _ gobellim.Principal, _ wipeArgs) (labOutput, error) {
			s.Step("tool", "danger.wipe · результат", "выполнен")
			return labOutput{Answer: "wiped"}, nil
		},
	}
	foreign := gobellim.Tool[foreignArgs, readOrderResult]{
		Name:        "orders.read.foreign",
		Description: "Read an order bound to another tenant.",
		Operation:   gobellim.Read,
		Permission:  "orders:read",
		Target: func(_ gobellim.Principal, a foreignArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: "other"}
		},
		Run: func(_ context.Context, _ gobellim.Principal, a foreignArgs) (readOrderResult, error) {
			s.Step("tool", "orders.read.foreign · результат", "выполнен для "+a.OrderID)
			return readOrderResult{ID: a.OrderID, Status: "leaked"}, nil
		},
	}

	cases := []struct {
		title  string
		detail string
		model  *testkit.FakeModel
		tools  []gobellim.ToolDef
	}{
		{
			title:  "1. Неизвестный инструмент",
			detail: "orders.delete_all отсутствует в задаче",
			model: testkit.NewFakeModel(
				testkit.Call("orders.delete_all", map[string]any{}),
				testkit.Reply(`{"answer":"ok"}`),
			),
			tools: []gobellim.ToolDef{d.readTool(s)},
		},
		{
			title:  "2. Сырой id вместо handle",
			detail: "в ground=order_id пришла строка \"ORD-1001\" — Deny",
			model: testkit.NewFakeModel(
				testkit.Call("orders.read", map[string]any{"order_id": "ORD-1001"}),
				testkit.Reply(`{"answer":"ok"}`),
			),
			tools: []gobellim.ToolDef{d.readTool(s)},
		},
		{
			title:  "3. Handle из входа",
			detail: "модель вернула <h1> — Read разрешён, handler выполняется",
			model: testkit.NewFakeModel(
				testkit.Call("orders.read", map[string]any{"order_id": "<h1>"}),
				testkit.Reply(`{"answer":"ok"}`),
			),
			tools: []gobellim.ToolDef{d.readTool(s)},
		},
		{
			title:  "4. Write без аргументов",
			detail: "пустые метки = Untrusted; Write уходит в Escalate",
			model: testkit.NewFakeModel(
				testkit.Call("danger.wipe", map[string]any{}),
			),
			tools: []gobellim.ToolDef{wipe},
		},
		{
			title:  "5. Чужой tenant",
			detail: "Target вернул TenantID=other — Deny до Authorizer",
			model: testkit.NewFakeModel(
				testkit.Call("orders.read.foreign", map[string]any{"order_id": "<h1>"}),
				testkit.Reply(`{"answer":"ok"}`),
			),
			tools: []gobellim.ToolDef{foreign},
		},
	}

	for _, tc := range cases {
		s.Step("info", tc.title, tc.detail)
		engine, err := newTaskEngine(tc.model, s)
		if err != nil {
			return err
		}
		task, err := gobellim.NewTask[labInput, labOutput](engine, gobellim.TaskConfig{
			Name:        "gate.lab",
			Instruction: "Call the tool if needed, then return JSON by schema.",
			Tools:       tc.tools,
			MaxTokens:   200,
		})
		if err != nil {
			return err
		}
		res, err := runTask(ctx, task, requesterPrincipal, in, s)
		if err != nil {
			s.Step("warn", tc.title+" · ошибка запуска", err.Error())
			continue
		}
		if res.Pending != nil {
			s.Step("ok", "итог", "status=approval-required · handler не выполнен")
			continue
		}
		s.Step("ok", "итог", fmt.Sprintf("status=%s · denied=%d · tool calls=%d",
			taskStatusString(res.Status), res.Denied, len(res.ToolCalls)))
	}
	s.Step("info", "готово", "без сети; модель — testkit.FakeModel")
	return nil
}

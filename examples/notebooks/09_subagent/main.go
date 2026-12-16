// Notebook 09: a parent Task calls a nested Task as a tool. The subagent shares
// the parent's Principal, Engine and Gate, runs its own model loop and tools,
// and its result returns to the parent model as Untrusted data. It also shows a
// nested write escalating inside the child without executing or leaking an
// approval to the parent.
// Run: cd examples/notebooks && go run ./09_subagent
package main

import (
	"context"
	"fmt"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/examples/notebooks/notebook"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type subagentArgs struct {
	Query string `json:"query" gobellim:"required"`
}

type subagentIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Query    string `json:"query" gobellim:"required"`
}

type subagentOut struct {
	Answer string `json:"answer" gobellim:"required"`
}

type readArgs struct {
	Query string `json:"query" gobellim:"required"`
}

type readResult struct {
	Hits []string `json:"hits"`
}

type refundArgs struct {
	Query string `json:"query" gobellim:"required"`
}

func main() {
	ctx := context.Background()
	p := gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"agent"}}
	parentCfg := func(sub gobellim.ToolDef) gobellim.TaskConfig {
		return gobellim.TaskConfig{
			Name:        "assistant",
			Instruction: "Use the researcher subagent for anything that needs reading order data.",
			Tools:       []gobellim.ToolDef{sub},
		}
	}

	notebook.Cell("1. Субагент — обычный инструмент родительской задачи", `
NewSubagentTool оборачивает дочерний Task в ToolDef: та же схема аргументов,
тот же Gate, тот же Principal, тот же Engine. Родительская модель видит имя
researcher и JSON-схему аргументов, как у любого другого инструмента.`)

	var innerRuns int
	readTool := gobellim.Tool[readArgs, readResult]{
		Name:        "orders.read",
		Description: "Read order data.",
		Operation:   gobellim.Read,
		Target: func(p gobellim.Principal, a readArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.Query, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
			innerRuns++
			fmt.Println("   ↳ tool Run executed")
			return readResult{Hits: []string{"ORD-1001: paid"}}, nil
		},
	}

	model := testkit.NewFakeModel(
		testkit.Call("researcher", subagentArgs{Query: "ORD-1001"}),
		testkit.Call("orders.read", readArgs{Query: "ORD-1001"}),
		testkit.Reply(`{"answer":"ORD-1001 is paid"}`),
		testkit.Reply(`{"answer":"Итог: ORD-1001 is paid"}`),
	)
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		panic(err)
	}
	child, err := gobellim.NewTask[subagentIn, subagentOut](engine, gobellim.TaskConfig{
		Name:        "researcher.child",
		Instruction: "Read the order and answer briefly.",
		Tools:       []gobellim.ToolDef{readTool},
	})
	if err != nil {
		panic(err)
	}
	subTool, err := gobellim.NewSubagentTool(child, gobellim.SubagentConfig[subagentArgs, subagentIn]{
		Name:        "researcher",
		Description: "Nested task: reads order data and summarizes it.",
		Operation:   gobellim.Compute,
		Input: func(_ context.Context, p gobellim.Principal, a subagentArgs) (subagentIn, error) {
			return subagentIn{TenantID: p.Tenant, Query: a.Query}, nil
		},
	})
	if err != nil {
		panic(err)
	}
	parent, err := gobellim.NewTask[subagentIn, subagentOut](engine, parentCfg(subTool))
	if err != nil {
		panic(err)
	}

	res, err := parent.Run(ctx, p, subagentIn{TenantID: p.Tenant, Query: "status?"})
	if err != nil {
		panic(err)
	}
	notebook.Result("status: %v", res.Status)
	notebook.Result("parent answer: %s", res.Output.Answer)
	notebook.Result("inner read tool runs: %d", innerRuns)
	notebook.Result("parent tool calls: %d (executed=%v)", len(res.ToolCalls), res.ToolCalls[0].Executed)
	notebook.Result("answer label: integrity=%s sensitivity=%s", res.Label.Integrity, res.Label.Sensitivity)

	notebook.Cell("2. Вложенный write эскалируется, но не исполняется и не отдаёт approval", `
Внутри субагента write-инструмент тоже проходит через Gate. Его аргументы
model-derived, поэтому Gate возвращает Escalate. Task субагента не исполняет
обработчик и не передаёт PendingAction родителю: субагент возвращает ошибку,
родительская задача завершается без внешнего эффекта.`)

	refundRuns := 0
	refundTool := gobellim.Tool[refundArgs, readResult]{
		Name:        "orders.refund",
		Description: "Refund an order.",
		Operation:   gobellim.Write,
		Target: func(p gobellim.Principal, a refundArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.Query, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, refundArgs) (readResult, error) {
			refundRuns++
			fmt.Println("   ↳ refund tool Run executed")
			return readResult{}, nil
		},
	}
	refundModel := testkit.NewFakeModel(
		testkit.Call("researcher", subagentArgs{Query: "ORD-1001"}),
		testkit.Call("orders.refund", refundArgs{Query: "ORD-1001"}),
		testkit.Reply(`{"answer":"Родитель получил ошибку субагента и завершился"}`),
	)
	refundEngine, err := gobellim.New(
		gobellim.WithModel(refundModel),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		panic(err)
	}
	refundChild, err := gobellim.NewTask[subagentIn, subagentOut](refundEngine, gobellim.TaskConfig{
		Name:        "researcher.refund",
		Instruction: "Propose a refund when asked.",
		Tools:       []gobellim.ToolDef{refundTool},
	})
	if err != nil {
		panic(err)
	}
	refundSub, err := gobellim.NewSubagentTool(refundChild, gobellim.SubagentConfig[subagentArgs, subagentIn]{
		Name:        "researcher",
		Description: "Nested task that may propose a write.",
		Operation:   gobellim.Compute,
		Input: func(_ context.Context, p gobellim.Principal, a subagentArgs) (subagentIn, error) {
			return subagentIn{TenantID: p.Tenant, Query: a.Query}, nil
		},
	})
	if err != nil {
		panic(err)
	}
	refundParent, err := gobellim.NewTask[subagentIn, subagentOut](refundEngine, parentCfg(refundSub))
	if err != nil {
		panic(err)
	}

	res, err = refundParent.Run(ctx, p, subagentIn{TenantID: p.Tenant, Query: "refund ORD-1001"})
	if err != nil {
		panic(err)
	}
	notebook.Result("status: %v", res.Status)
	notebook.Result("parent pending action: %v", res.Pending != nil)
	notebook.Result("refund tool runs: %d", refundRuns)
	notebook.Result("nested error reached parent model: %v",
		strings.Contains(res.ToolCalls[0].Error, "requires approval"))
	notebook.Result("parent answer: %s", res.Output.Answer)
}

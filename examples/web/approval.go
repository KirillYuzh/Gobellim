package main

import (
	"context"
	"errors"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type triageInput struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	TicketID string `json:"ticket_id" gobellim:"source=application,required"`
	OrderID  string `json:"order_id" gobellim:"source=application,required,ref"`
	Text     string `json:"text" gobellim:"required,sensitivity=patterns"`
}

type triageOutput struct {
	Category string `json:"category" gobellim:"required,oneof=billing|technical|other"`
	Reply    string `json:"reply" gobellim:"required"`
}

const defaultTicketText = "Хочу вернуть 4900 центов за повреждённый товар."

var (
	requesterPrincipal = gobellim.Principal{UserID: "agent", Tenant: "demo", Roles: []string{"agent"}}
	approverPrincipal  = gobellim.Principal{UserID: "manager", Tenant: "demo", Roles: []string{"manager"}}
)

func newTriageTask(engine *gobellim.Engine, d *demoStore, s *runSession) (*gobellim.Task[triageInput, triageOutput], error) {
	return gobellim.NewTask[triageInput, triageOutput](engine, gobellim.TaskConfig{
		Name: "web.triage",
		Instruction: "Ты сотрудник поддержки. Если клиент просит вернуть деньги, сначала вызови orders.read с order_id handle из входа, " +
			"затем вызови orders.refund с тем же handle и суммой в центах. Всегда передавай handle (вида <h1>), не придумывай id. " +
			"Если возврат не нужен, верни только JSON по схеме с полями category и reply.",
		Tools:     []gobellim.ToolDef{d.readTool(s), d.refundTool(s)},
		MaxTokens: 500,
		FourEyes:  true,
	})
}

func triageInputFor(message string) triageInput {
	return triageInput{
		TenantID: "demo",
		TicketID: "TKT-1",
		OrderID:  "ORD-1001",
		Text:     messageOrDefault(message, defaultTicketText),
	}
}

// runRefundApproval: the model escalates orders.refund, the human approves,
// ExecuteApproved runs it once, and a second call must hit ErrApprovalReplay.
func runRefundApproval(ctx context.Context, s *runSession, env *envConfig, req runRequest) error {
	mdl, err := env.model()
	if err != nil {
		return err
	}
	d := newDemoStore()
	engine, err := newTaskEngine(mdl, s)
	if err != nil {
		return err
	}
	task, err := newTriageTask(engine, d, s)
	if err != nil {
		return err
	}
	in := triageInputFor(req.Message)

	res, err := runTask(ctx, task, requesterPrincipal, in, s)
	if err != nil {
		return err
	}
	if res.Pending == nil {
		if res.Status == gobellim.TaskCompleted {
			s.Answer(res.Output.Reply)
			s.Step("info", "возврат не предложен", "модель ответила без вызова orders.refund")
			return nil
		}
		return fmt.Errorf("ожидали PendingAction, статус %s", taskStatusString(res.Status))
	}

	approved, err := s.AskApproval(ctx, res.Pending.Card)
	if err != nil {
		return err
	}
	if !approved {
		s.Step("approval", "решение", "отклонено человеком — orders.refund не выполнялся")
		return nil
	}
	s.Step("approval", "решение", "одобрено · approver=manager")

	out, rec, err := task.ExecuteApproved(ctx, requesterPrincipal, approverPrincipal, res.Pending)
	if err != nil {
		return fmt.Errorf("ExecuteApproved: %w", err)
	}
	s.Step("ok", "ExecuteApproved", fmt.Sprintf("decision=%s · executed=%v · tool=%s", rec.Decision.Kind, rec.Executed, rec.Name))

	_, _, replayErr := task.ExecuteApproved(ctx, requesterPrincipal, approverPrincipal, res.Pending)
	if errors.Is(replayErr, gobellim.ErrApprovalReplay) {
		s.Step("ok", "повторный ExecuteApproved", "ErrApprovalReplay — nonce одноразовый, handler не вызван")
	} else {
		s.Step("warn", "повторный ExecuteApproved", fmt.Sprintf("ожидали ErrApprovalReplay, получили: %v", replayErr))
	}
	s.Step("info", "результат", "orders.refund вернул "+formatJSON(out))
	return nil
}

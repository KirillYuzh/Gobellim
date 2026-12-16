package main

import (
	"context"
	"errors"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
)

type refundCase struct {
	Pending  gobellim.PendingAction
	Executed bool
	RefundID string
	Notified bool
}

// runRefundFlow wraps the same triage Task in a flow: propose suspends on the
// approval, Resume executes and notifies.
func runRefundFlow(ctx context.Context, s *runSession, env *envConfig, req runRequest) error {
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
	s.Step("info", "flow", "propose → approve(manager, four-eyes) → notify")

	wf, err := flow.FromEngine[refundCase](engine, "web-refund-flow")
	if err != nil {
		return err
	}
	wf.Step("propose", func(ctx context.Context, p gobellim.Principal, st *refundCase) error {
		s.Step("flow", "step propose", "Task внутри flow предлагает возврат")
		res, err := runTask(ctx, task, p, in, s)
		if err != nil {
			return err
		}
		if res.Pending == nil {
			if res.Status == gobellim.TaskCompleted {
				return fmt.Errorf("модель не предложила возврат (reply=%q)", res.Output.Reply)
			}
			return fmt.Errorf("ожидали PendingAction, статус %s", taskStatusString(res.Status))
		}
		st.Pending = *res.Pending
		return nil
	}).ApproveTask("manager", task, flow.ApproveTaskConfig[refundCase]{
		Pending:          func(st refundCase) *gobellim.PendingAction { return &st.Pending },
		Permission:       "orders:refund:approve",
		ActionPermission: "orders:refund",
		FourEyes:         true,
		OnResult: func(_ context.Context, st *refundCase, out any, rec gobellim.ToolCallRecord) error {
			st.Executed = rec.Executed
			if r, ok := out.(refundResult); ok {
				st.RefundID = r.RefundID
			}
			return nil
		},
	}).Step("notify", func(_ context.Context, _ gobellim.Principal, st *refundCase) error {
		st.Notified = true
		s.Step("flow", "step notify", fmt.Sprintf("клиенту сообщено · refund_id=%s", st.RefundID))
		return nil
	})
	if err := wf.Err(); err != nil {
		return err
	}

	res, err := wf.Run(ctx, requesterPrincipal, refundCase{})
	if err != nil {
		return err
	}
	s.Step("flow", "Run → "+res.Status.String(), "run_id="+res.RunID)
	if res.Status != flow.Suspended || res.Suspension == nil {
		s.Step("warn", "ожидали Suspended", "state="+formatJSON(res.State))
		return nil
	}

	approved, err := s.AskApproval(ctx, res.Suspension.Card)
	if err != nil {
		return err
	}
	verdict := flow.VerdictReject
	if approved {
		verdict = flow.VerdictApprove
	}
	out, err := wf.Resume(ctx, approverPrincipal, *res.Suspension, res.State, verdict)
	if err != nil {
		return fmt.Errorf("flow.Resume: %w", err)
	}
	s.Step("flow", "Resume → "+out.Status.String(),
		fmt.Sprintf("executed=%v · notified=%v · refund_id=%s", out.State.Executed, out.State.Notified, out.State.RefundID))

	_, replayErr := wf.Resume(ctx, approverPrincipal, *res.Suspension, res.State, flow.VerdictApprove)
	switch {
	case errors.Is(replayErr, flow.ErrReplay):
		s.Step("ok", "повторный Resume", "ErrReplay — nonce уже занят, действие не выполнится дважды")
	case replayErr != nil:
		s.Step("ok", "повторный Resume", "отклонён: "+replayErr.Error())
	default:
		s.Step("warn", "повторный Resume", "неожиданно прошёл повторно")
	}
	return nil
}

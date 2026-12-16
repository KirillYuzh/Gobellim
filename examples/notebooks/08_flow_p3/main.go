// Notebook 08: P3 flow — Branch, Loop, Parallel, an approval inside a branch,
// durable RunStore checkpoints and crash recovery with an idempotency key.
// Run: go run ./examples/notebooks/08_flow_p3
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/examples/notebooks/notebook"
	"github.com/KirillYuzh/Gobellim/flow"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type nbAskIn struct {
	TenantID string `gobellim:"source=principal,required"`
	Question string `gobellim:"required,sensitivity=patterns"`
}

type nbAskOut struct {
	Answer string `gobellim:"required"`
}

type notebookState struct {
	Kind       string
	Question   string
	Answer     string
	Checks     map[string]string
	Path       []string
	Keys       []string
	Done       bool
	ApproverID string
}

// crashOnceRunStore saves with the embedded MemRunStore but can fail one Save
// to simulate a process crash between an external effect and its checkpoint.
type crashOnceRunStore struct {
	*flow.MemRunStore
	armed bool
	skip  int
}

func (s *crashOnceRunStore) armSkipCheckpoints(n int) {
	s.armed = true
	s.skip = n
}

func (s *crashOnceRunStore) Save(ctx context.Context, runID string, rec flow.RunRecord, lease flow.Lease) error {
	if s.armed {
		if s.skip > 0 {
			s.skip--
		} else {
			s.armed = false
			return fmt.Errorf("%w: simulated crash before checkpoint", flow.ErrLeaseLost)
		}
	}
	return s.MemRunStore.Save(ctx, runID, rec, lease)
}

func main() {
	ctx := context.Background()
	requester := gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"requester"}}
	approver := gobellim.Principal{UserID: "m-1", Tenant: "acme", Roles: []string{"approver"}}

	notebook.Cell("1. Модель и Task внутри ветки", `
FakeModel отвечает детерминированно, без сети. Task живёт внутри case
"refund" узла Branch: маршрут выбирает код приложения, а не модель.`)
	model := testkit.NewFakeModel(testkit.Reply(`{"Answer":"Возврат возможен в течение 14 дней."}`))
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		panic(err)
	}
	task, err := gobellim.NewTask[nbAskIn, nbAskOut](engine, gobellim.TaskConfig{
		Name:        "notebook.triage",
		Instruction: "Answer in one sentence. Return JSON with the Answer field.",
		MaxTokens:   128,
	})
	if err != nil {
		panic(err)
	}

	notebook.Cell("2. Дерево: Branch + Parallel + Approve + Loop", `
Parallel даёт каждой ветви JSON-копию состояния; merge — явный шаг.
Approve стоит внутри ветки "refund". Loop ограничен max=3 и ждёт s.Done.`)
	runStore := &crashOnceRunStore{MemRunStore: flow.NewMemRunStore()}
	wf, err := flow.New[notebookState]("p3-notebook",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
		flow.WithStore(flow.NewMemStore()),
		flow.WithRunStore(runStore, time.Minute),
		flow.WithTTL(time.Hour),
	)
	if err != nil {
		panic(err)
	}

	var (
		attempts int
		effects  int
		keys     []string
		applied  = map[string]bool{}
	)

	wf.Branch("route",
		func(_ context.Context, _ gobellim.Principal, s notebookState) (string, error) {
			return s.Kind, nil
		},
		map[string]func(*flow.Flow[notebookState]){
			"refund": func(c *flow.Flow[notebookState]) {
				c.Step("assess", func(ctx context.Context, p gobellim.Principal, s *notebookState) error {
					out, err := task.Run(ctx, p, nbAskIn{TenantID: p.Tenant, Question: s.Question})
					if err != nil {
						return err
					}
					s.Answer = out.Output.Answer
					s.Checks = map[string]string{}
					s.Path = append(s.Path, "assess")
					return nil
				})
				c.Parallel("checks", []flow.ParallelBranch[notebookState]{
					{
						ID: "limit",
						Run: func(_ context.Context, _ gobellim.Principal, s notebookState) (notebookState, error) {
							s.Checks["limit"] = "ok"
							s.Path = append(s.Path, "branch-limit")
							return s, nil
						},
					},
					{
						ID: "fraud",
						Run: func(_ context.Context, _ gobellim.Principal, s notebookState) (notebookState, error) {
							s.Checks["fraud"] = "clear"
							s.Path = append(s.Path, "branch-fraud")
							return s, nil
						},
					},
				}, func(_ context.Context, _ gobellim.Principal, s *notebookState, results map[string]notebookState) error {
					// Parent state is untouched until this explicit merge.
					if len(s.Checks) != 0 || len(s.Path) != 1 || s.Path[0] != "assess" {
						return errors.New("parallel branch mutated parent before merge")
					}
					for id, result := range results {
						s.Checks[id] = result.Checks[id]
					}
					s.Path = append(s.Path, "merge")
					return nil
				})
				c.Approve("manager", flow.ApproveConfig[notebookState]{
					Permission:       "refund:approve",
					ActionPermission: "orders:refund",
					FourEyes:         true,
					Card: func(_ context.Context, _ gobellim.Principal, s notebookState) (gobellim.ApprovalCard, error) {
						args, err := json.Marshal(map[string]any{
							"kind":   s.Kind,
							"checks": s.Checks,
						})
						if err != nil {
							return gobellim.ApprovalCard{}, err
						}
						return gobellim.ApprovalCard{
							Tool:      "orders.refund",
							Operation: gobellim.Write,
							Args:      args,
							Reason:    s.Answer,
						}, nil
					},
					Target: func(_ context.Context, p gobellim.Principal, _ notebookState) (gobellim.Resource, error) {
						return gobellim.Resource{Type: "order", ID: "A-1042", TenantID: p.Tenant}, nil
					},
				})
				c.Loop("finalize", 3,
					func(_ context.Context, _ gobellim.Principal, s notebookState) (bool, error) {
						return s.Done, nil
					},
					func(body *flow.Flow[notebookState]) {
						body.Step("apply", func(ctx context.Context, _ gobellim.Principal, s *notebookState) error {
							key := flow.StepKeyFrom(ctx)
							attempts++
							keys = append(keys, key)
							s.Keys = append(s.Keys, key)
							// The external effect is idempotent by StepKeyFrom: a retry
							// after a crash carries the same key and is not applied twice.
							if !applied[key] {
								applied[key] = true
								effects++
							}
							if ap, ok := flow.ApproverFrom(ctx); ok {
								s.ApproverID = ap.UserID
							}
							s.Path = append(s.Path, "apply")
							s.Done = true
							return nil
						})
					})
			},
			"other": func(c *flow.Flow[notebookState]) {
				c.Step("skip", func(_ context.Context, _ gobellim.Principal, s *notebookState) error {
					s.Path = append(s.Path, "skip")
					return nil
				})
			},
		})
	if err := wf.Err(); err != nil {
		panic(err)
	}

	notebook.Cell("3. Run → Suspended внутри ветки", `
Run исполняет assess и Parallel, затем останавливается на Approve внутри
case "refund". RunStore сохраняет Suspended-запись с Requester и Cursor.`)
	res, err := wf.Run(ctx, requester, notebookState{
		Kind:     "refund",
		Question: "Можно ли вернуть товар?",
	})
	if err != nil {
		panic(err)
	}
	notebook.Result("status: %v, path: %v", res.Status, res.State.Path)
	notebook.Result("checks merged: %v", res.State.Checks)
	notebook.Result("answer: %s", res.State.Answer)
	notebook.Result("approval step: %s, cursor frames: %d", res.Suspension.Card.Step, len(res.Suspension.Cursor))
	rec, found, err := runStore.Load(ctx, res.RunID)
	if err != nil || !found {
		panic(fmt.Sprintf("load record found=%v err=%v", found, err))
	}
	notebook.Result("stored record: status=%v requester=%s approver=%q", rec.Status, rec.Requester.UserID, rec.Approver.UserID)

	notebook.Cell("4. Падение после эффекта до чекпоинта", `
Resume одобряет действие, apply выполняется, но запись чекпоинта после него
падает (ErrLeaseLost). Внешний эффект уже произошёл, запись осталась Running
на шаге apply.`)
	runStore.armSkipCheckpoints(1)
	out, err := wf.Resume(ctx, approver, *res.Suspension, res.State, flow.VerdictApprove)
	notebook.Result("resume status=%v, ErrLeaseLost=%v", out.Status, errors.Is(err, flow.ErrLeaseLost))
	notebook.Result("apply attempts=%d, applied effects=%d (idempotency key dedup)", attempts, effects)

	notebook.Cell("5. Continue → тот же ключ, без повторного эффекта", `
Continue восстанавливает состояние и курсор из Running-записи, восстанавливает
ApproverFrom из RunRecord.Approver и повторяет шаг с ТЕМ ЖЕ StepKeyFrom.
Внешняя система дедуплицирует по ключу: at-least-once + idempotency key.`)
	cont, err := wf.Continue(ctx, requester, res.RunID)
	if err != nil {
		panic(err)
	}
	sameKey := len(keys) == 2 && keys[0] == keys[1]
	notebook.Result("continue status=%v, path: %v", cont.Status, cont.State.Path)
	notebook.Result("apply attempts=%d, applied effects=%d, same key=%v", attempts, effects, sameKey)
	notebook.Result("step key length=%d, restored approver=%q", len(cont.State.Keys[0]), cont.State.ApproverID)

	notebook.Cell("6. Повторный Resume → ErrReplay", `
Nonce одобрения уже занят: повторный клиентский Resume не исполняет шаг,
Continue на Done-записи тоже ничего не запускает.`)
	_, err = wf.Resume(ctx, approver, *res.Suspension, res.State, flow.VerdictApprove)
	notebook.Result("replay detected: %v (errors.Is(ErrReplay)=%v)", err, errors.Is(err, flow.ErrReplay))
	doneAgain, err := wf.Continue(ctx, requester, res.RunID)
	if err != nil {
		panic(err)
	}
	notebook.Result("continue on Done: status=%v, effects=%d", doneAgain.Status, effects)
	final, found, err := runStore.Load(ctx, res.RunID)
	if err != nil || !found {
		panic(fmt.Sprintf("load final found=%v err=%v", found, err))
	}
	notebook.Result("final record: status=%v, effects=%d", final.Status, effects)

	fmt.Println()
}

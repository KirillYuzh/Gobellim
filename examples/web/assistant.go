package main

import (
	"context"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type assistantInput struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	OrderID  string `json:"order_id" gobellim:"ref"`
	Message  string `json:"message" gobellim:"required,sensitivity=patterns"`
}

type assistantOutput struct {
	Answer string `json:"answer" gobellim:"required"`
}

const defaultAssistantQuestion = "Покажи все заказы, затем прочитай ORD-1001 и коротко скажи, сколько он стоит и какой у него статус."

func runAssistant(ctx context.Context, s *runSession, env *envConfig, req runRequest) error {
	mdl, err := env.model()
	if err != nil {
		return err
	}
	d := newDemoStore()
	engine, err := newTaskEngine(mdl, s)
	if err != nil {
		return err
	}
	// GigaChat after function calls sometimes wraps or breaks the final JSON;
	// the default single repair attempt is not enough in practice.
	jsonRetries := 3
	task, err := gobellim.NewTask[assistantInput, assistantOutput](engine, gobellim.TaskConfig{
		Name: "web.assistant",
		Instruction: "Ты ассистент поддержки. Чтобы показать заказы, вызови orders.list. " +
			"Чтобы прочитать заказ, вызови orders.read и передай в order_id готовый handle из поля order_id входа (например <h1>), а не придуманную строку. " +
			"После вызовов верни только JSON по схеме с коротким однострочным answer на русском.",
		Tools:              []gobellim.ToolDef{d.listTool(s), d.readTool(s)},
		MaxTokens:          500,
		InvalidJSONRetries: &jsonRetries,
	})
	if err != nil {
		return err
	}

	question := messageOrDefault(req.Message, defaultAssistantQuestion)
	p := gobellim.Principal{UserID: "agent", Tenant: "demo", Roles: []string{"agent"}}
	res, err := runTask(ctx, task, p, assistantInput{
		TenantID: "demo",
		OrderID:  orderIDRE.FindString(question),
		Message:  question,
	}, s)
	if err != nil {
		return err
	}
	if res.Status != gobellim.TaskCompleted {
		return fmt.Errorf("задача завершилась со статусом %s", taskStatusString(res.Status))
	}
	s.Answer(res.Output.Answer)
	if res.Denied > 0 {
		s.Step("warn", "Gate отклонил вызовы", fmt.Sprintf("denied=%d", res.Denied))
	}
	return nil
}

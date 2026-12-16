package main

import (
	"context"
	"errors"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const defaultStreamQuestion = "Почему Gate между LLM и инструментами надёжнее, чем просьба в промпте «не делай опасных действий»? Ответь в 3 предложениях."

// runStreamChat calls StreamingModel.Stream directly, without a Task: no Gate,
// no tools, only text deltas.
func runStreamChat(ctx context.Context, s *runSession, env *envConfig, req runRequest) error {
	mdl, err := env.model()
	if err != nil {
		return err
	}
	sm, ok := mdl.(gobellim.StreamingModel)
	if !ok {
		return errors.New("модель не реализует StreamingModel")
	}

	question := messageOrDefault(req.Message, defaultStreamQuestion)
	s.Step("info", "StreamingModel", "gigachat.Model.Stream напрямую, без Task")

	modelReq := gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem, Content: "Ты краткий технический ассистент. Отвечай по-русски, 2–3 предложениями, без markdown."},
			{Role: gobellim.RoleUser, Content: question},
		},
		MaxTokens: 250,
	}

	done := false
	for upd, serr := range sm.Stream(ctx, modelReq) {
		if serr != nil {
			return serr
		}
		switch upd.Kind {
		case gobellim.StreamTextDelta:
			s.streamDelta(upd.Text)
		case gobellim.StreamDone:
			done = true
		}
	}
	if !done {
		return errors.New("поток завершился без StreamDone")
	}
	s.Step("ok", "stream завершён", "")
	return nil
}

func messageOrDefault(msg, fallback string) string {
	if text := strings.TrimSpace(msg); text != "" {
		return text
	}
	return fallback
}

package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
	"github.com/KirillYuzh/Gobellim/plugins/model/gigachat"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type liveState struct {
	Mode   string
	Answer string
}

// TestLiveGigaChatInsideBranchLoop is opt-in: it is skipped unless
// GIGACHAT_LIVE=1 and reads GIGACHAT_AUTH_KEY/SCOPE from examples/.env. The key
// is never logged or included in errors.
func TestLiveGigaChatInsideBranchLoop(t *testing.T) {
	if os.Getenv("GIGACHAT_LIVE") != "1" {
		t.Skip("set GIGACHAT_LIVE=1 to call the real GigaChat API")
	}
	if err := loadLiveEnv("../../.env"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("examples/.env not found")
		}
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
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	type askIn struct {
		TenantID string `gobellim:"source=principal,required"`
		Question string `gobellim:"required"`
	}
	type askOut struct {
		Answer string `gobellim:"required"`
	}
	task, err := gobellim.NewTask[askIn, askOut](engine, gobellim.TaskConfig{
		Name:        "gigachat.p3.live",
		Instruction: "Answer in Russian, briefly. Return JSON with the Answer field.",
		MaxTokens:   200,
	})
	if err != nil {
		t.Fatal(err)
	}

	wf, err := flow.New[liveState]("p3-live",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
		flow.WithMaxWallTime(120*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Branch("route",
		func(_ context.Context, _ gobellim.Principal, s liveState) (string, error) {
			return s.Mode, nil
		},
		map[string]func(*flow.Flow[liveState]){
			"ask": func(c *flow.Flow[liveState]) {
				c.Loop("once", 2,
					func(_ context.Context, _ gobellim.Principal, s liveState) (bool, error) {
						return s.Answer != "", nil
					},
					func(body *flow.Flow[liveState]) {
						body.Step("ask", func(ctx context.Context, p gobellim.Principal, s *liveState) error {
							res, err := task.Run(ctx, p, askIn{
								TenantID: p.Tenant,
								Question: "Ответь одним словом: да. Верни JSON с полем Answer.",
							})
							if err != nil {
								return err
							}
							s.Answer = res.Output.Answer
							return nil
						})
					})
			},
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	res, err := wf.Run(ctx, gobellim.Principal{UserID: "u-1", Tenant: "acme"}, liveState{Mode: "ask"})
	if err != nil || res.Status != flow.Done || strings.TrimSpace(res.State.Answer) == "" {
		t.Fatalf("live flow status=%v answer=%q err=%v", res.Status, res.State.Answer, err)
	}
	t.Logf("live GigaChat answer: %s", res.State.Answer)
}

// loadLiveEnv reads KEY=VALUE pairs from path into the process environment
// without overriding already-set variables or logging values.
func loadLiveEnv(path string) error {
	data, err := os.ReadFile(path) //nolint:gosec // G304: reads the local env file selected by the test
	if err != nil {
		return err
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			continue
		}
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

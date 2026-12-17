package lab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/plugins/model/gigachat"
)

var (
	liveMu       sync.Mutex
	liveModel    *gigachat.Model
	liveModelErr error
	liveLoaded   bool
)

// loadExamplesEnv reads KEY=VALUE pairs from ../.env (or .env) without
// overriding variables that are already set. The GigaChat key is never logged.
func loadExamplesEnv() error {
	for _, candidate := range []string{
		filepath.Join(moduleRoot(), "..", ".env"),
		filepath.Join(moduleRoot(), ".env"),
		".env",
	} {
		data, err := os.ReadFile(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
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
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			if key == "" {
				continue
			}
			if _, exists := os.LookupEnv(key); exists {
				continue
			}
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("live: set env %s: %w", key, err)
			}
		}
		return nil
	}
	return nil
}

// liveGigaChatModel returns the GigaChat adapter configured from examples/.env.
// It is intended for opt-in live tests and example ports; offline tests must not
// depend on it.
func liveGigaChatModel() (*gigachat.Model, error) {
	liveMu.Lock()
	defer liveMu.Unlock()
	if liveLoaded {
		return liveModel, liveModelErr
	}
	liveLoaded = true
	if err := loadExamplesEnv(); err != nil {
		liveModelErr = err
		return nil, err
	}
	key := os.Getenv("GIGACHAT_AUTH_KEY")
	if key == "" {
		liveModelErr = errors.New("live: GIGACHAT_AUTH_KEY is not set")
		return nil, liveModelErr
	}
	model, err := gigachat.New(gigachat.Config{
		AuthKey:     key,
		Scope:       os.Getenv("SCOPE"),
		InsecureTLS: os.Getenv("GIGACHAT_INSECURE_TLS") == "1",
	})
	if err != nil {
		liveModelErr = fmt.Errorf("live: %w", err)
		return nil, liveModelErr
	}
	liveModel = model
	return model, nil
}

// liveEnabled reports whether opt-in live tests were requested.
func liveEnabled() bool {
	if os.Getenv("GIGACHAT_LIVE") != "1" {
		return false
	}
	if err := loadExamplesEnv(); err != nil {
		return false
	}
	return os.Getenv("GIGACHAT_AUTH_KEY") != ""
}

// liveChat asks the configured GigaChat model one bounded chat turn.
func liveChat(ctx context.Context, system, user string) (string, error) {
	model, err := liveGigaChatModel()
	if err != nil {
		return "", err
	}
	if ctx == nil {
		return "", errors.New("live: context is required")
	}
	msgs := []gobellim.Message{{Role: gobellim.RoleUser, Content: user}}
	if system != "" {
		msgs = append([]gobellim.Message{{Role: gobellim.RoleSystem, Content: system}}, msgs...)
	}
	resp, err := model.Chat(ctx, gobellim.Request{
		Messages:  msgs,
		MaxTokens: 512,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Message.Content), nil
}

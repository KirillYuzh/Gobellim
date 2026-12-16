package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/plugins/model/gigachat"
)

// envConfig holds the GigaChat connection settings. The key is read from the
// environment or examples/.env and is never printed.
type envConfig struct {
	authKey     string
	scope       string
	insecureTLS bool

	mu       sync.Mutex
	cached   gobellim.Model
	override gobellim.Model // test seam and -mock
}

func (e *envConfig) model() (gobellim.Model, error) {
	if e.override != nil {
		return e.override, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cached != nil {
		return e.cached, nil
	}
	if e.authKey == "" {
		return nil, errors.New("GIGACHAT_AUTH_KEY не задан: положите ключ в examples/.env или задайте переменную окружения")
	}
	m, err := gigachat.New(gigachat.Config{
		AuthKey:     e.authKey,
		Scope:       e.scope,
		InsecureTLS: e.insecureTLS,
	})
	if err != nil {
		return nil, fmt.Errorf("gigachat: %w", err)
	}
	e.cached = m
	return m, nil
}

// loadEnvFiles reads KEY=VALUE pairs from an explicit path or from the first
// default location that exists. Existing environment variables win.
func loadEnvFiles(path string) error {
	if path != "" {
		if err := loadEnvFile(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("env file %q not found", path)
			}
			return err
		}
		return nil
	}
	for _, candidate := range []string{"examples/.env", "../.env", ".env"} {
		err := loadEnvFile(candidate)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func loadEnvFile(path string) error {
	data, err := os.ReadFile(path) //nolint:gosec // G304: reads the local env file selected by the user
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
		value = trimEnvQuotes(strings.TrimSpace(value))
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("set env %s: %w", key, err)
		}
	}
	return nil
}

func trimEnvQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

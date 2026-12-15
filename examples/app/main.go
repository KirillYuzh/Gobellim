package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/plugins/model/gigachat"
)

func main() {
	if err := run(); err != nil {
		slog.Error("gobellim example app failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	mock := flag.Bool("mock", false, "use the deterministic offline mock model")
	envPath := flag.String("env", "", "path to env file (default: examples/.env, then .env)")
	insecureTLS := flag.Bool("insecure-tls", false, "skip GigaChat TLS verification (explicit opt-in)")
	flag.Parse()

	if err := loadEnvFiles(*envPath); err != nil {
		return err
	}

	useMock := *mock || os.Getenv("APP_MOCK") == "1"
	var model gobellim.Model
	if useMock {
		model = newMockModel()
	} else {
		authKey := os.Getenv("GIGACHAT_AUTH_KEY")
		if authKey == "" {
			return errors.New("GIGACHAT_AUTH_KEY is not set; use -mock for offline mode or put the key in examples/.env")
		}
		gc, err := gigachat.New(gigachat.Config{
			AuthKey:     authKey,
			Scope:       os.Getenv("SCOPE"),
			InsecureTLS: *insecureTLS,
		})
		if err != nil {
			return fmt.Errorf("create gigachat model: %w", err)
		}
		model = gc
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	a, err := newApp(model, gobellim.SlogSink{Logger: logger})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           newHandler(a),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	mode := "gigachat"
	if useMock {
		mode = "mock"
	}
	logger.Info("gobellim example app listening", "addr", *addr, "model", mode)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// loadEnvFiles reads KEY=VALUE pairs from an explicit -env path or from the
// first existing default location. Existing environment variables always win.
// Values are never logged or included in returned errors.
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
	for _, candidate := range []string{"examples/.env", ".env"} {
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
		value = strings.TrimSpace(value)
		if key == "" {
			continue
		}
		value = trimEnvQuotes(value)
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

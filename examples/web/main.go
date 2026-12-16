package main

import (
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("gobellim web example failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:8787", "HTTP listen address")
	mock := flag.Bool("mock", false, "use the deterministic offline mock model")
	envPath := flag.String("env", "", "path to env file (default: examples/.env, ../.env, .env)")
	insecureTLS := flag.Bool("insecure-tls", false, "skip GigaChat TLS verification (explicit opt-in)")
	webDir := flag.String("web", "frontend/dist", "built frontend directory")
	flag.Parse()

	if err := loadEnvFiles(*envPath); err != nil {
		return err
	}
	cfg := &envConfig{
		authKey:     os.Getenv("GIGACHAT_AUTH_KEY"),
		scope:       os.Getenv("SCOPE"),
		insecureTLS: *insecureTLS || os.Getenv("GIGACHAT_INSECURE_TLS") == "1",
	}
	if *mock {
		cfg.override = mockModel{}
	}

	dir := resolveWebDir(*webDir)
	if dir == "" {
		slog.Warn("frontend is not built", "hint", "cd examples/web/frontend && npm install && npm run build")
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := &http.Server{
		Addr:              *addr,
		Handler:           newApp(cfg, dir).routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	mode := "gigachat"
	if *mock {
		mode = "mock"
	}
	logger.Info("gobellim web example listening", "addr", *addr, "model", mode, "web", dir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func resolveWebDir(dir string) string {
	for _, candidate := range []string{dir, "examples/web/" + dir} {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil {
				return candidate
			}
		}
	}
	return ""
}

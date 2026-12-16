package main

import (
	"context"
	"os"
	"testing"
)

// TestLiveGigaChat is an opt-in smoke test against the real GigaChat API.
// It is skipped unless GIGACHAT_LIVE=1 and reads the key from examples/.env.
func TestLiveGigaChat(t *testing.T) {
	if os.Getenv("GIGACHAT_LIVE") != "1" {
		t.Skip("set GIGACHAT_LIVE=1 to call the real GigaChat API")
	}
	if err := loadEnvFile("../.env"); err != nil {
		t.Fatal(err)
	}
	cfg := &envConfig{
		authKey:     os.Getenv("GIGACHAT_AUTH_KEY"),
		scope:       os.Getenv("SCOPE"),
		insecureTLS: os.Getenv("GIGACHAT_INSECURE_TLS") == "1",
	}
	if cfg.authKey == "" {
		t.Fatal("GIGACHAT_AUTH_KEY is empty in examples/.env")
	}
	s, cap := newCaptureSession("live")
	if err := runStreamChat(context.Background(), s, cfg, runRequest{}); err != nil {
		t.Fatalf("runStreamChat: %v", err)
	}
	var streamed string
	for _, ev := range cap.events {
		if ev.Kind == "delta" {
			streamed += ev.Text
		}
	}
	if streamed == "" {
		t.Fatal("expected streamed text from GigaChat")
	}
	t.Logf("GigaChat streamed %d chars", len([]rune(streamed)))
}

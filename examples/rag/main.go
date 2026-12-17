package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KirillYuzh/Gobellim/examples/rag/internal/lab"
	"github.com/KirillYuzh/Gobellim/examples/rag/internal/recipes"
	"github.com/KirillYuzh/Gobellim/examples/rag/internal/server"
)

func main() {
	list := flag.Bool("list", false, "print available recipes and exit")
	recipe := flag.String("recipe", "", "recipe name for one-shot search")
	question := flag.String("q", "", "question text for one-shot search")
	topK := flag.Int("topk", 5, "number of chunks to return (1..50)")
	addr := flag.String("addr", "127.0.0.1:8788", "HTTP listen address")
	webDir := flag.String("web", "frontend/dist", "built frontend directory")
	flag.Parse()

	if *list {
		for _, r := range recipes.List() {
			line, _, _ := strings.Cut(r.Description, "\n")
			fmt.Printf("%-14s %s\n", r.Name, line)
		}
		return
	}
	if *recipe != "" || *question != "" {
		if err := runOneShot(*recipe, *question, *topK); err != nil {
			fmt.Fprintln(os.Stderr, "rag:", err)
			os.Exit(1)
		}
		return
	}

	dir := resolveWebDir(*webDir)
	if dir == "" {
		slog.Warn("frontend is not built", "hint", "cd examples/rag/frontend && npm install && npm run build")
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.New(dir),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	logger.Info("rag lab listening", "addr", *addr, "web", dir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "rag:", err)
		os.Exit(1)
	}
}

func runOneShot(name, question string, topK int) error {
	recipe, ok := recipes.Find(name)
	if !ok {
		return fmt.Errorf("unknown recipe %q; use -list", name)
	}
	if topK < 1 || topK > 50 {
		return fmt.Errorf("top-k must be between 1 and 50")
	}
	if strings.TrimSpace(question) == "" {
		return fmt.Errorf("question is required")
	}
	ctx := context.Background()
	l, err := lab.BuildLab(ctx)
	if err != nil {
		return err
	}
	defer l.Close()
	chunks, err := recipes.Run(ctx, l, recipe, question, topK)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(chunks, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

func resolveWebDir(dir string) string {
	for _, candidate := range []string{dir, "examples/rag/" + dir} {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil {
				return candidate
			}
		}
	}
	return ""
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KirillYuzh/Gobellim/examples/rag/internal/lab"
	"github.com/KirillYuzh/Gobellim/examples/rag/internal/recipes"
)

const (
	ragMaxRequestBodyBytes   = 16 << 10
	ragSearchTimeout         = 5 * time.Minute
	ragMaxConcurrentSearches = 1
)

type app struct {
	webDir string
	sem    chan struct{}
}

func newApp(webDir string) *app {
	return &app{
		webDir: webDir,
		sem:    make(chan struct{}, ragMaxConcurrentSearches),
	}
}

func New(webDir string) http.Handler { return newApp(webDir).routes() }

type searchRequest struct {
	Recipe   string `json:"recipe"`
	Question string `json:"question"`
	TopK     int    `json:"top_k"`
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/recipes", a.handleRecipes)
	mux.HandleFunc("POST /api/search", a.handleSearch)
	mux.HandleFunc("/", a.handleStatic)
	return a.guard(mux)
}

func (a *app) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")

		if !allowedHost(r.Host) {
			writeError(w, http.StatusForbidden, "host not allowed")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r.Host) {
			writeError(w, http.StatusForbidden, "origin not allowed")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			switch r.URL.Path {
			case "/api/healthz", "/api/recipes":
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", "GET")
					writeError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
			case "/api/search":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", "POST")
					writeError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
				if !jsonContentTypeOK(r) {
					writeError(w, http.StatusUnsupportedMediaType, "content type must be application/json")
					return
				}
			}
		} else {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				writeError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			if !staticPathAllowed(r) {
				writeError(w, http.StatusBadRequest, "invalid path")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) handleRecipes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, recipes.List())
}

func (a *app) handleSearch(w http.ResponseWriter, r *http.Request) {
	var req searchRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	recipe, ok := recipes.Find(req.Recipe)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown recipe")
		return
	}
	if strings.TrimSpace(req.Question) == "" {
		writeError(w, http.StatusBadRequest, "question is required")
		return
	}
	topK := req.TopK
	if topK == 0 {
		topK = 5
	}
	if topK < 1 || topK > 50 {
		writeError(w, http.StatusBadRequest, "top-k must be between 1 and 50")
		return
	}

	select {
	case a.sem <- struct{}{}:
		defer func() { <-a.sem }()
	default:
		writeError(w, http.StatusServiceUnavailable, "server busy")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), ragSearchTimeout)
	defer cancel()

	l, err := lab.BuildLab(ctx)
	if err != nil {
		slog.Warn("rag lab build failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "index unavailable")
		return
	}
	defer l.Close()

	chunks, err := recipes.Run(ctx, l, recipe, req.Question, topK)
	if err != nil {
		slog.Warn("rag search failed", "recipe", recipe.Name, "error", err)
		writeError(w, http.StatusInternalServerError, publicSearchError(err))
		return
	}
	if chunks == nil {
		chunks = []recipes.Chunk{}
	}
	writeJSON(w, http.StatusOK, chunks)
}

func publicSearchError(err error) string {
	if strings.Contains(err.Error(), "collection") && strings.Contains(err.Error(), "is empty") {
		return err.Error()
	}
	return "search failed"
}

func allowedHost(hostport string) bool {
	if hostport == "" {
		return false
	}
	host := hostport
	if h, port, err := net.SplitHostPort(hostport); err == nil {
		host = h
		if port == "" {
			return false
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	} else if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		host = hostport[1 : len(hostport)-1]
	}
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func sameOrigin(origin, requestHost string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, requestHost)
}

func jsonContentTypeOK(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func staticPathAllowed(r *http.Request) bool {
	if r.URL.RawPath != "" || strings.Contains(r.URL.EscapedPath(), "%") {
		return false
	}
	if strings.Contains(r.URL.Path, "\\") || strings.ContainsRune(r.URL.Path, 0) {
		return false
	}
	for _, seg := range strings.Split(r.URL.Path, "/") {
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

func (a *app) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !staticPathAllowed(r) {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	if a.webDir == "" {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	file := ""
	if rel != "" {
		resolved, ok := a.resolveStatic(rel)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid path")
			return
		}
		if info, err := os.Stat(resolved); err == nil && !info.IsDir() {
			file = resolved
		}
	}
	if file == "" {
		resolved, ok := a.resolveStatic("index.html")
		if !ok {
			http.NotFound(w, r)
			return
		}
		file = resolved
	}
	http.ServeFile(w, r, file)
}

func (a *app) resolveStatic(rel string) (string, bool) {
	base, err := filepath.Abs(a.webDir)
	if err != nil {
		return "", false
	}
	target := filepath.Clean(filepath.Join(base, filepath.FromSlash(rel)))
	if target != base && !strings.HasPrefix(target, base+string(os.PathSeparator)) {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		resolvedBase, berr := filepath.EvalSymlinks(base)
		if berr != nil {
			return "", false
		}
		if resolved != resolvedBase && !strings.HasPrefix(resolved, resolvedBase+string(os.PathSeparator)) {
			return "", false
		}
		target = resolved
	}
	return target, true
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, ragMaxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON body")
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid JSON body")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

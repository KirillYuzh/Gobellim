package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"sync"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const (
	maxRequestBodyBytes    = 64 << 10
	maxConcurrentScenarios = 4
	scenarioTimeout        = 2 * time.Minute
	sseWriteTimeout        = 10 * time.Second
)

type app struct {
	env    *envConfig
	webDir string

	mu       sync.Mutex
	sessions map[string]*runSession
	sem      chan struct{}
}

func newApp(env *envConfig, webDir string) *app {
	return &app{
		env:      env,
		webDir:   webDir,
		sessions: make(map[string]*runSession),
		sem:      make(chan struct{}, maxConcurrentScenarios),
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/scenarios/{name}", a.handleScenario)
	mux.HandleFunc("POST /api/sessions/{id}/approval", a.handleApproval)
	mux.HandleFunc("/", a.handleStatic)
	return a.guard(mux)
}

// guard is the single HTTP boundary: baseline headers, local Host only,
// same-origin Origin when present, JSON content type for JSON POST routes, and
// GET/HEAD plus path validation for static files.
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
			switch {
			case r.URL.Path == "/api/healthz":
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", "GET")
					writeError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
			case scenarioPath(r.URL.Path), approvalPath(r.URL.Path):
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

func scenarioPath(p string) bool {
	return strings.HasPrefix(p, "/api/scenarios/") && len(p) > len("/api/scenarios/")
}

func approvalPath(p string) bool {
	return strings.HasPrefix(p, "/api/sessions/") && strings.HasSuffix(p, "/approval")
}

func jsonContentTypeOK(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return scenarioPath(r.URL.Path) && (r.Body == nil || r.ContentLength == 0)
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

func (a *app) handleScenario(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	run, ok := scenarios()[name]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown scenario")
		return
	}
	var req runRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}

	select {
	case a.sem <- struct{}{}:
		defer func() { <-a.sem }()
	default:
		writeError(w, http.StatusServiceUnavailable, "server busy")
		return
	}

	id, err := newID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), scenarioTimeout)
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	rc := http.NewResponseController(w)
	sess := newRunSession(id, func(ev traceEvent) error {
		data, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			cancel()
			return err
		}
		flusher.Flush()
		return nil
	})
	a.mu.Lock()
	a.sessions[id] = sess
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.sessions, id)
		a.mu.Unlock()
		sess.clearPendingApproval()
		sess.close()
	}()

	if err := run(ctx, sess, a.env, req); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
		slog.Warn("scenario failed", "scenario", name, "code", publicError(err))
		sess.emit(traceEvent{Kind: "error", Title: "ошибка", Body: publicError(err)})
	}
	sess.emit(traceEvent{Kind: "done"})
}

func publicError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, gobellim.ErrInvalidArgs):
		return "модель вернула некорректный JSON"
	case errors.Is(err, gobellim.ErrMaxSteps):
		return "превышен лимит шагов"
	default:
		return "scenario failed"
	}
}

type approvalRequest struct {
	Decision string `json:"decision"`
}

func (a *app) handleApproval(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req approvalRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if req.Decision != "approve" && req.Decision != "reject" {
		writeError(w, http.StatusBadRequest, "decision must be approve or reject")
		return
	}
	a.mu.Lock()
	sess := a.sessions[id]
	a.mu.Unlock()
	if sess == nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if err := sess.decide(req.Decision); err != nil {
		switch {
		case errors.Is(err, errNoPendingApproval):
			writeError(w, http.StatusConflict, "no pending approval")
		case errors.Is(err, errAlreadyDecided):
			writeError(w, http.StatusConflict, "already decided")
		default:
			writeError(w, http.StatusConflict, "approval conflict")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"decision": req.Decision})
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

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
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

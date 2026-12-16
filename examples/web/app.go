package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

const maxRequestBodyBytes = 64 << 10

type app struct {
	env    *envConfig
	webDir string

	mu       sync.Mutex
	sessions map[string]*runSession
}

func newApp(env *envConfig, webDir string) *app {
	return &app{
		env:      env,
		webDir:   webDir,
		sessions: make(map[string]*runSession),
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
	return mux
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

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	id, err := newID()
	if err != nil {
		return
	}
	var writeMu sync.Mutex
	sess := &runSession{
		id:        id,
		approvals: make(chan string, 1),
		writeEvent: func(ev traceEvent) error {
			data, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			writeMu.Lock()
			defer writeMu.Unlock()
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return err
			}
			flusher.Flush()
			return nil
		},
	}
	a.mu.Lock()
	a.sessions[id] = sess
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.sessions, id)
		a.mu.Unlock()
	}()

	if err := run(r.Context(), sess, a.env, req); err != nil && !errors.Is(err, context.Canceled) {
		_ = sess.writeEvent(traceEvent{Kind: "error", Title: "ошибка", Body: err.Error()})
	}
	_ = sess.writeEvent(traceEvent{Kind: "done"})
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
	select {
	case sess.approvals <- req.Decision:
		writeJSON(w, http.StatusOK, map[string]string{"decision": req.Decision})
	default:
		writeError(w, http.StatusConflict, "already decided")
	}
}

func (a *app) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if a.webDir == "" {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	file := filepath.Join(a.webDir, filepath.FromSlash(rel))
	if rel == "" {
		file = filepath.Join(a.webDir, "index.html")
	}
	if info, err := os.Stat(file); err != nil || info.IsDir() {
		file = filepath.Join(a.webDir, "index.html")
	}
	http.ServeFile(w, r, file)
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

// Package replay records deterministic model responses and replays them without
// network access.
package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
)

var (
	// ErrDigestMismatch means the tape has no entry for the request's digest.
	ErrDigestMismatch = errors.New("replay: no recorded response for request digest")
	// ErrExhausted means every recorded response for this digest was already played.
	ErrExhausted = errors.New("replay: recorded responses exhausted")
)

const tapeVersion = 1

// Record is one recorded model response keyed by the digest of its request.
// It never stores the request content, only its digest.
type Record struct {
	Digest   string            `json:"digest"`
	Response gobellim.Response `json:"response"`
}

type tape struct {
	Version int      `json:"version"`
	Entries []Record `json:"entries"`
}

// Recorder wraps a Model and records every successful response alongside the
// SHA-256 digest of the request that produced it.
type Recorder struct {
	next gobellim.Model

	mu      sync.Mutex
	records []Record
}

// NewRecorder returns a Recorder around next.
func NewRecorder(next gobellim.Model) (*Recorder, error) {
	if next == nil {
		return nil, errors.New("replay: nil model")
	}
	return &Recorder{next: next}, nil
}

// Chat calls next and records the returned response.
func (r *Recorder) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	if ctx == nil {
		return gobellim.Response{}, errors.New("replay: nil context")
	}
	if err := ctx.Err(); err != nil {
		return gobellim.Response{}, err
	}
	digest := RequestDigest(req)
	resp, err := r.next.Chat(ctx, req)
	if err != nil {
		return resp, err
	}
	r.mu.Lock()
	r.records = append(r.records, Record{Digest: digest, Response: cloneResponse(resp)})
	r.mu.Unlock()
	return resp, nil
}

// Save writes all records as deterministic JSON. No timestamps or random data
// are included.
func (r *Recorder) Save(w io.Writer) error {
	r.mu.Lock()
	entries := make([]Record, len(r.records))
	copy(entries, r.records)
	r.mu.Unlock()

	b, err := json.Marshal(tape{Version: tapeVersion, Entries: entries})
	if err != nil {
		return fmt.Errorf("replay: encode tape: %w", err)
	}
	n, err := w.Write(b)
	if err != nil {
		return fmt.Errorf("replay: write tape: %w", err)
	}
	if n != len(b) {
		return fmt.Errorf("replay: write tape: %w", io.ErrShortWrite)
	}
	return nil
}

// Load reads a tape written by Recorder.Save and returns a Player for it. It
// rejects unknown fields, a missing or null entries list, and trailing data
// after the tape object.
func Load(r io.Reader) (*Player, error) {
	var t struct {
		Version int       `json:"version"`
		Entries *[]Record `json:"entries"`
	}
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("replay: decode tape: %w", err)
	}
	if t.Version != tapeVersion {
		return nil, fmt.Errorf("replay: unsupported tape version %d", t.Version)
	}
	if t.Entries == nil {
		return nil, errors.New("replay: tape has no entries")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("replay: trailing data after tape")
	}
	return NewPlayer(*t.Entries)
}

// Player replays recorded responses by request digest. Each recorded response
// is consumed once, in order for requests with the same digest.
type Player struct {
	mu     sync.Mutex
	queues map[string][]gobellim.Response
}

// NewPlayer builds a Player from recorded entries.
func NewPlayer(records []Record) (*Player, error) {
	p := &Player{queues: make(map[string][]gobellim.Response)}
	for i, rec := range records {
		if rec.Digest == "" {
			return nil, fmt.Errorf("replay: record %d has empty digest", i)
		}
		p.queues[rec.Digest] = append(p.queues[rec.Digest], cloneResponse(rec.Response))
	}
	return p, nil
}

// Chat returns the next recorded response for the request digest. It fails
// explicitly when the digest is unknown or its recorded responses are exhausted.
func (p *Player) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	if ctx == nil {
		return gobellim.Response{}, errors.New("replay: nil context")
	}
	if err := ctx.Err(); err != nil {
		return gobellim.Response{}, err
	}
	digest := RequestDigest(req)

	p.mu.Lock()
	defer p.mu.Unlock()
	q, ok := p.queues[digest]
	if !ok {
		return gobellim.Response{}, fmt.Errorf("%w: %s", ErrDigestMismatch, digest)
	}
	if len(q) == 0 {
		return gobellim.Response{}, fmt.Errorf("%w: %s", ErrExhausted, digest)
	}
	resp := cloneResponse(q[0])
	p.queues[digest] = q[1:]
	return resp, nil
}

// RequestDigest returns the hex SHA-256 of the canonical JSON rendering of req.
// Only the digest is stored, never the request's messages or arguments.
func RequestDigest(req gobellim.Request) string {
	c := canonicalRequest{
		Messages:   make([]canonicalMessage, 0, len(req.Messages)),
		Tools:      make([]canonicalTool, 0, len(req.Tools)),
		JSONSchema: canonicalJSON(req.JSONSchema),
		MaxTokens:  req.MaxTokens,
	}
	for _, m := range req.Messages {
		cm := canonicalMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		for _, tc := range m.ToolCalls {
			cm.ToolCalls = append(cm.ToolCalls, canonicalToolCall{
				ID:   tc.ID,
				Name: tc.Name,
				Args: canonicalJSON(json.RawMessage(tc.Args)),
			})
		}
		c.Messages = append(c.Messages, cm)
	}
	for _, t := range req.Tools {
		c.Tools = append(c.Tools, canonicalTool{
			Name:        t.Name,
			Description: t.Description,
			Schema:      canonicalJSON(t.Schema),
		})
	}
	// canonicalRequest contains only JSON-safe types, so Marshal cannot fail.
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type canonicalRequest struct {
	Messages   []canonicalMessage `json:"messages"`
	Tools      []canonicalTool    `json:"tools"`
	JSONSchema string             `json:"json_schema,omitempty"`
	MaxTokens  int                `json:"max_tokens,omitempty"`
}

type canonicalMessage struct {
	Role       gobellim.Role       `json:"role"`
	Content    string              `json:"content"`
	ToolCalls  []canonicalToolCall `json:"tool_calls,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
	Name       string              `json:"name,omitempty"`
}

type canonicalToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args string `json:"args"`
}

type canonicalTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

func canonicalJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return string(raw)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return string(raw)
	}
	b, err := json.Marshal(normalizeJSON(v))
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// canonicalNumber marshals as a JSON number literal, not a string, so a
// normalized number never collides with a JSON string of the same spelling.
type canonicalNumber string

func (n canonicalNumber) MarshalJSON() ([]byte, error) { return []byte(n), nil }

func normalizeJSON(v any) any {
	switch x := v.(type) {
	case json.Number:
		return canonicalNumber(normalizeNumber(x))
	case []any:
		for i := range x {
			x[i] = normalizeJSON(x[i])
		}
		return x
	case map[string]any:
		for k, item := range x {
			x[k] = normalizeJSON(item)
		}
		return x
	default:
		return v
	}
}

// normalizeNumber renders a JSON number in a canonical exact decimal form so
// 1, 1.0 and 1e0 hash alike without losing precision on large integers.
func normalizeNumber(n json.Number) string {
	s := string(n)
	if len(s) > 512 {
		return s
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(s[i+1:])
		if err != nil || exp < -200 || exp > 200 {
			return s
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return s
	}
	den := new(big.Int).Set(r.Denom())
	rem := new(big.Int)
	factor := func(div *big.Int) int {
		count := 0
		for {
			q, m := new(big.Int).QuoRem(den, div, rem)
			if m.Sign() != 0 {
				break
			}
			den = q
			count++
		}
		return count
	}
	twos := factor(big.NewInt(2))
	fives := factor(big.NewInt(5))
	if den.Cmp(big.NewInt(1)) != 0 {
		return s
	}
	scale := max(twos, fives)
	if scale > 200 {
		return s
	}
	out := r.FloatString(scale)
	if len(out) > 512 {
		return s
	}
	return out
}

func cloneResponse(r gobellim.Response) gobellim.Response {
	out := r
	if r.Message.ToolCalls != nil {
		out.Message.ToolCalls = make([]gobellim.ToolCall, len(r.Message.ToolCalls))
		copy(out.Message.ToolCalls, r.Message.ToolCalls)
	}
	return out
}

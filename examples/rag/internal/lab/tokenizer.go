package lab

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"unicode"
)

type tokenPiece struct {
	Text  string
	Score float64
}

func (p *tokenPiece) UnmarshalJSON(data []byte) error {
	var raw [2]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := json.Unmarshal(raw[0], &p.Text); err != nil {
		return err
	}
	return json.Unmarshal(raw[1], &p.Score)
}

type tokenizerFile struct {
	Model struct {
		Type  string       `json:"type"`
		Vocab []tokenPiece `json:"vocab"`
		UnkID int          `json:"unk_id"`
	} `json:"model"`
}

type e5Tokenizer struct {
	vocab     map[string]int
	scores    []float64
	maxPiece  int
	unkID     int64
	unkScore  float64
	bosID     int64
	eosID     int64
	padID     int64
	maxTokens int
}

func loadE5Tokenizer(path string, maxTokens int) (*e5Tokenizer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read tokenizer: %w", err)
	}
	var file tokenizerFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse tokenizer: %w", err)
	}
	if file.Model.Type != "Unigram" {
		return nil, fmt.Errorf("unsupported tokenizer model %q", file.Model.Type)
	}
	if len(file.Model.Vocab) == 0 {
		return nil, fmt.Errorf("tokenizer vocabulary is empty")
	}
	t := &e5Tokenizer{
		vocab:     make(map[string]int, len(file.Model.Vocab)),
		scores:    make([]float64, len(file.Model.Vocab)),
		maxPiece:  1,
		unkID:     int64(file.Model.UnkID),
		bosID:     0,
		eosID:     2,
		padID:     1,
		maxTokens: maxTokens,
	}
	minScore := math.Inf(1)
	for i, p := range file.Model.Vocab {
		t.vocab[p.Text] = i
		t.scores[i] = p.Score
		if len([]rune(p.Text)) > t.maxPiece {
			t.maxPiece = len([]rune(p.Text))
		}
		if p.Score < minScore {
			minScore = p.Score
		}
	}
	if math.IsInf(minScore, 0) {
		minScore = -10
	}
	t.unkScore = minScore - 10.0
	return t, nil
}

func (t *e5Tokenizer) normalize(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text) + 1)
	for _, r := range text {
		if r == ' ' {
			b.WriteRune('▁')
			continue
		}
		if unicode.IsSpace(r) {
			b.WriteRune('▁')
			continue
		}
		b.WriteRune(r)
	}
	if !strings.HasPrefix(b.String(), "▁") {
		return "▁" + b.String()
	}
	return b.String()
}

func (t *e5Tokenizer) Encode(text string) []int64 {
	norm := t.normalize(text)
	out := make([]int64, 0, 64)
	out = append(out, t.bosID)
	if norm != "" {
		runes := []rune(norm)
		n := len(runes)
		best := make([]float64, n+1)
		prev := make([]int, n+1)
		prevID := make([]int, n+1)
		for i := 1; i <= n; i++ {
			best[i] = math.Inf(-1)
			prev[i] = -1
			prevID[i] = -1
		}
		best[0] = 0
		for i := 0; i < n; i++ {
			if math.IsInf(best[i], -1) {
				continue
			}
			matched := false
			maxL := t.maxPiece
			if n-i < maxL {
				maxL = n - i
			}
			for l := 1; l <= maxL; l++ {
				id, ok := t.vocab[string(runes[i:i+l])]
				if !ok {
					continue
				}
				matched = true
				cand := best[i] + t.scores[id]
				if cand > best[i+l] {
					best[i+l] = cand
					prev[i+l] = i
					prevID[i+l] = id
				}
			}
			if !matched {
				cand := best[i] + t.unkScore
				if cand > best[i+1] {
					best[i+1] = cand
					prev[i+1] = i
					prevID[i+1] = int(t.unkID)
				}
			}
		}
		ids := make([]int64, 0, n)
		for pos := n; pos > 0; {
			p := prev[pos]
			if p < 0 {
				ids = append(ids, t.unkID)
				break
			}
			ids = append(ids, int64(prevID[pos]))
			pos = p
		}
		for i, j := 0, len(ids)-1; i < j; i, j = i+1, j-1 {
			ids[i], ids[j] = ids[j], ids[i]
		}
		out = append(out, ids...)
	}
	out = append(out, t.eosID)
	if len(out) > t.maxTokens {
		out = out[:t.maxTokens-1]
		out = append(out, t.eosID)
	}
	return out
}

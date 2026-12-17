package lab

import (
	"context"
	"math"
	"path/filepath"
	"slices"
	"testing"
)

func TestE5TokenizerMatchesReference(t *testing.T) {
	tok, err := loadE5Tokenizer(filepath.Join(modelDir(), "tokenizer.json"), e5MaxTokens)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		text string
		want []int64
	}{
		{"The Rust Reference", []int64{0, 581, 144222, 215996, 2}},
		{"lifetime elision", []int64{0, 6897, 6032, 15296, 6889, 2}},
		{"What is a match expression?", []int64{0, 4865, 83, 10, 14858, 125195, 32, 2}},
		{"operator expressions", []int64{0, 39933, 125195, 7, 2}},
	}
	for _, tc := range cases {
		got := tok.Encode(tc.text)
		if !slices.Equal(got, tc.want) {
			t.Errorf("Encode(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestE5EmbedderSmoke(t *testing.T) {
	emb, err := NewE5Embedder(modelDir())
	if err != nil {
		t.Fatal(err)
	}
	defer emb.Close()
	ctx := context.Background()
	q, err := emb.EmbedQuery(ctx, "how do lifetimes avoid dangling references?")
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 384 {
		t.Fatalf("dim = %d, want 384", len(q))
	}
	var norm float64
	for _, x := range q {
		norm += float64(x) * float64(x)
	}
	if math.Abs(norm-1) > 1e-4 {
		t.Fatalf("query norm = %v, want 1", norm)
	}
	good, err := emb.EmbedPassage(ctx, "Lifetime elision is an inference rule for omitting lifetime annotations in function signatures.")
	if err != nil {
		t.Fatal(err)
	}
	bad, err := emb.EmbedPassage(ctx, "Operator expressions include arithmetic, comparison and bitwise operators.")
	if err != nil {
		t.Fatal(err)
	}
	goodScore := dot(q, good)
	badScore := dot(q, bad)
	if goodScore <= badScore {
		t.Fatalf("expected lifetime passage %.4f > operator passage %.4f", goodScore, badScore)
	}
}

func dot(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

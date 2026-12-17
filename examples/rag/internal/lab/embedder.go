package lab

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/onnxruntime/include
#cgo LDFLAGS: -L${SRCDIR}/../../third_party/onnxruntime/lib -lonnxruntime -Wl,-rpath,${SRCDIR}/../../third_party/onnxruntime/lib
#include "ortshim.h"
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"unsafe"
)

const (
	e5Dimensions     = 384
	e5MaxTokens      = 512
	onnxErrorBufSize = 1024
	e5BatchSize      = 16
)

// E5Embedder runs intfloat/multilingual-e5-small through ONNX Runtime via CGo.
type E5Embedder struct {
	mu    sync.Mutex
	shim  *C.OrtShim
	tok   *e5Tokenizer
	dim   int
	model string
}

func NewE5Embedder(modelDir string) (*E5Embedder, error) {
	if modelDir == "" {
		return nil, errors.New("rag: model dir is required")
	}
	modelPath := os.Getenv("RAG_E5_MODEL")
	if modelPath == "" {
		candidate := filepath.Join(modelDir, "onnx", "model_int8.onnx")
		if _, err := os.Stat(candidate); err == nil {
			modelPath = candidate
		} else {
			modelPath = filepath.Join(modelDir, "onnx", "model.onnx")
		}
	}
	if _, err := os.Stat(modelPath); err != nil {
		return nil, fmt.Errorf("rag: model file: %w", err)
	}
	tok, err := loadE5Tokenizer(filepath.Join(modelDir, "tokenizer.json"), e5MaxTokens)
	if err != nil {
		return nil, err
	}
	var errBuf [onnxErrorBufSize]C.char
	cPath := C.CString(modelPath)
	defer C.free(unsafe.Pointer(cPath))
	shim := C.ortshim_create(cPath, &errBuf[0], onnxErrorBufSize)
	if shim == nil {
		return nil, fmt.Errorf("rag: create onnx session: %s", C.GoString(&errBuf[0]))
	}
	return &E5Embedder{shim: shim, tok: tok, dim: e5Dimensions, model: modelPath}, nil
}

func (e *E5Embedder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shim != nil {
		C.ortshim_destroy(e.shim)
		e.shim = nil
	}
	return nil
}

func (e *E5Embedder) Dimensions() int { return e.dim }

// EmbedQuery embeds asking-side text with the E5 query prefix.
func (e *E5Embedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.embedPrefixedBatch(ctx, []string{text}, "query: ")
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errors.New("rag: embedder returned no vector")
	}
	return vecs[0], nil
}

// EmbedPassage embeds indexing-side text with the E5 passage prefix.
func (e *E5Embedder) EmbedPassage(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.embedPrefixedBatch(ctx, []string{text}, "passage: ")
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errors.New("rag: embedder returned no vector")
	}
	return vecs[0], nil
}

// Embed implements a generic vector port without an E5 role prefix.
func (e *E5Embedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.embedPrefixedBatch(ctx, []string{text}, "")
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errors.New("rag: embedder returned no vector")
	}
	return vecs[0], nil
}

// EmbedPassageBatch embeds many passages in length-sorted ONNX batches, which
// keeps padding small and makes indexing substantially faster.
func (e *E5Embedder) EmbedPassageBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	idsList := make([][]int64, len(texts))
	for i, text := range texts {
		idsList[i] = e.tok.Encode("passage: " + text)
		if len(idsList[i]) == 0 {
			return nil, errors.New("rag: empty encoding")
		}
	}
	order := make([]int, len(texts))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		return len(idsList[order[i]]) < len(idsList[order[j]])
	})
	out := make([][]float32, len(texts))
	for start := 0; start < len(order); start += e5BatchSize {
		end := start + e5BatchSize
		if end > len(order) {
			end = len(order)
		}
		batch := make([][]int64, 0, end-start)
		for _, idx := range order[start:end] {
			batch = append(batch, idsList[idx])
		}
		vecs, err := e.embedIDs(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("rag: embed batch [%d:%d]: %w", start, end, err)
		}
		for j, vec := range vecs {
			out[order[start+j]] = vec
		}
	}
	return out, nil
}

// EmbedTokens returns normalized token-level hidden states for late interaction.
func (e *E5Embedder) EmbedTokens(ctx context.Context, text string) ([][]float32, error) {
	ids := e.tok.Encode(text)
	if len(ids) == 0 {
		return nil, errors.New("rag: empty encoding")
	}
	rows, seq, _, err := e.runBatchRaw(ctx, [][]int64{ids})
	if err != nil {
		return nil, err
	}
	out := make([][]float32, seq)
	for i := 0; i < seq; i++ {
		vec := make([]float32, e.dim)
		copy(vec, rows[i*e.dim:(i+1)*e.dim])
		l2Normalize(vec)
		out[i] = vec
	}
	return out, nil
}

func (e *E5Embedder) embedPrefixedBatch(ctx context.Context, texts []string, prefix string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	idsList := make([][]int64, len(texts))
	for i, text := range texts {
		idsList[i] = e.tok.Encode(prefix + text)
		if len(idsList[i]) == 0 {
			return nil, errors.New("rag: empty encoding")
		}
	}
	return e.embedIDs(ctx, idsList)
}

func (e *E5Embedder) embedIDs(ctx context.Context, idsList [][]int64) ([][]float32, error) {
	rows, seq, lens, err := e.runBatchRaw(ctx, idsList)
	if err != nil {
		return nil, err
	}
	vecs := make([][]float32, len(idsList))
	for i := range idsList {
		vec := make([]float32, e.dim)
		for pos := 0; pos < lens[i]; pos++ {
			offset := (i*seq + pos) * e.dim
			row := rows[offset : offset+e.dim]
			for d := 0; d < e.dim; d++ {
				vec[d] += row[d]
			}
		}
		inv := float32(1) / float32(lens[i])
		for d := range vec {
			vec[d] *= inv
		}
		l2Normalize(vec)
		vecs[i] = vec
	}
	return vecs, nil
}

// runBatchRaw runs padded batches [B, maxLen] and returns flattened [B*maxLen*dim]
// last_hidden_state together with the padded sequence length and real token lengths.
func (e *E5Embedder) runBatchRaw(ctx context.Context, idsList [][]int64) ([]float32, int, []int, error) {
	if ctx == nil {
		return nil, 0, nil, errors.New("rag: context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, nil, err
	}
	batch := len(idsList)
	if batch == 0 {
		return nil, 0, nil, errors.New("rag: empty batch")
	}
	maxLen := 0
	lens := make([]int, batch)
	for i, ids := range idsList {
		lens[i] = len(ids)
		if len(ids) > maxLen {
			maxLen = len(ids)
		}
	}
	if maxLen == 0 {
		return nil, 0, nil, errors.New("rag: empty encoding")
	}
	total := batch * maxLen
	idsPtr := C.malloc(C.size_t(total * 8))
	maskPtr := C.malloc(C.size_t(total * 8))
	typesPtr := C.malloc(C.size_t(total * 8))
	defer C.free(idsPtr)
	defer C.free(maskPtr)
	defer C.free(typesPtr)
	idsFlat := unsafe.Slice((*int64)(idsPtr), total)
	maskFlat := unsafe.Slice((*int64)(maskPtr), total)
	typesFlat := unsafe.Slice((*int64)(typesPtr), total)
	for b := 0; b < batch; b++ {
		base := b * maxLen
		for pos := 0; pos < maxLen; pos++ {
			if pos < lens[b] {
				idsFlat[base+pos] = idsList[b][pos]
				maskFlat[base+pos] = 1
			} else {
				idsFlat[base+pos] = e.tok.padID
				maskFlat[base+pos] = 0
			}
			typesFlat[base+pos] = 0
		}
	}
	outCap := total * e.dim
	outPtr := C.malloc(C.size_t(outCap * 4))
	defer C.free(outPtr)
	var outLen C.int64_t
	var errBuf [onnxErrorBufSize]C.char

	e.mu.Lock()
	if e.shim == nil {
		e.mu.Unlock()
		return nil, 0, nil, errors.New("rag: embedder is closed")
	}
	rc := C.ortshim_run(e.shim,
		(*C.int64_t)(idsPtr),
		(*C.int64_t)(maskPtr),
		(*C.int64_t)(typesPtr),
		C.int64_t(batch),
		C.int64_t(maxLen),
		(*C.float)(outPtr),
		C.int64_t(outCap),
		&outLen,
		&errBuf[0],
		onnxErrorBufSize,
	)
	e.mu.Unlock()
	if rc != 0 {
		return nil, 0, nil, fmt.Errorf("rag: onnx run: %s", C.GoString(&errBuf[0]))
	}
	if int(outLen) != outCap {
		return nil, 0, nil, fmt.Errorf("rag: unexpected output size %d, want %d", outLen, outCap)
	}
	out := unsafe.Slice((*float32)(outPtr), outCap)
	result := make([]float32, outCap)
	copy(result, out)
	return result, maxLen, lens, nil
}

func l2Normalize(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	norm := math.Sqrt(sum)
	if norm == 0 {
		return
	}
	inv := float32(1 / norm)
	for i := range v {
		v[i] *= inv
	}
}

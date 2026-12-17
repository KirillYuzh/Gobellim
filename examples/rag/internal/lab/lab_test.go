package lab

import (
	"context"
	"sync"
	"testing"
)

var (
	labOnce  sync.Once
	labValue *Lab
	labErr   error
)

func mustLab(t *testing.T) *Lab {
	t.Helper()
	labOnce.Do(func() {
		labValue, labErr = BuildLab(context.Background())
	})
	if labErr != nil {
		t.Fatalf("build lab: %v", labErr)
	}
	return labValue
}

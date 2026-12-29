package gobellim

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemClaims(t *testing.T) {
	ctx := context.Background()

	t.Run("single use and expiry boundary", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		m := NewMemClaims()
		m.Now = func() time.Time { return now }
		exp := now.Add(time.Hour)

		if ok, err := m.Claim(ctx, "n1", exp); err != nil || !ok {
			t.Fatalf("first claim: ok=%v err=%v", ok, err)
		}
		if ok, err := m.Claim(ctx, "n1", exp); err != nil || ok {
			t.Fatalf("second claim: ok=%v err=%v", ok, err)
		}
		now = exp.Add(-time.Nanosecond)
		if ok, err := m.Claim(ctx, "n1", exp); err != nil || ok {
			t.Fatalf("claim one tick before expiry: ok=%v err=%v, want live", ok, err)
		}
		// Liveness is now.Before(expiresAt): at the expiry instant the nonce is
		// expired and can be claimed again.
		now = exp
		if ok, err := m.Claim(ctx, "n1", exp.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("claim at expiry boundary: ok=%v err=%v, want reusable", ok, err)
		}
		if ok, err := m.Claim(ctx, "n1", exp.Add(time.Hour)); err != nil || ok {
			t.Fatalf("reuse while live: ok=%v err=%v, want refused", ok, err)
		}
	})

	t.Run("reuse after expiry", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		m := NewMemClaims()
		m.Now = func() time.Time { return now }

		if ok, err := m.Claim(ctx, "n2", now.Add(-time.Second)); err != nil || !ok {
			t.Fatalf("expired nonce refused on first use: ok=%v err=%v", ok, err)
		}
		if ok, err := m.Claim(ctx, "n2", now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("expired nonce was not reusable: ok=%v err=%v", ok, err)
		}
		now = now.Add(2 * time.Hour)
		if ok, err := m.Claim(ctx, "n2", now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("reuse after expiry: ok=%v err=%v", ok, err)
		}
	})

	t.Run("forget", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		m := NewMemClaims()
		m.Now = func() time.Time { return now }

		if ok, err := m.Claim(ctx, "drop", now.Add(30*time.Minute)); err != nil || !ok {
			t.Fatalf("claim drop: ok=%v err=%v", ok, err)
		}
		if ok, err := m.Claim(ctx, "keep", now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("claim keep: ok=%v err=%v", ok, err)
		}
		m.Forget(now.Add(45 * time.Minute))
		if ok, err := m.Claim(ctx, "keep", now.Add(time.Hour)); err != nil || ok {
			t.Fatalf("Forget dropped a live nonce: ok=%v err=%v", ok, err)
		}
		if ok, err := m.Claim(ctx, "drop", now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("Forget did not drop the expired nonce: ok=%v err=%v", ok, err)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		m := NewMemClaims()
		m.Now = func() time.Time { return now }
		canceled, cancel := context.WithCancel(ctx)
		cancel()

		if ok, err := m.Claim(canceled, "n3", now.Add(time.Hour)); err == nil || ok {
			t.Fatalf("claim with canceled context: ok=%v err=%v", ok, err)
		}
		if ok, err := m.Claim(ctx, "n3", now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("canceled claim consumed the nonce: ok=%v err=%v", ok, err)
		}
	})

	t.Run("full store releases expired entries", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		m := NewMemClaims()
		m.Now = func() time.Time { return now }
		m.MaxEntries = 1

		if ok, err := m.Claim(ctx, "old", now.Add(time.Minute)); err != nil || !ok {
			t.Fatalf("claim old: ok=%v err=%v", ok, err)
		}
		if ok, err := m.Claim(ctx, "blocked", now.Add(time.Hour)); !errors.Is(err, ErrClaimStoreFull) || ok {
			t.Fatalf("claim while full: ok=%v err=%v, want full", ok, err)
		}
		now = now.Add(time.Minute + time.Nanosecond)
		if ok, err := m.Claim(ctx, "new", now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("claim after expiry: ok=%v err=%v, want freed slot", ok, err)
		}
	})
}

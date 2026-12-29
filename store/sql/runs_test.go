package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
)

var _ flow.RunStore = (*RunStore)(nil)

type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("fakeRow: %d destinations for %d values", len(dest), len(r.values))
	}
	for i, d := range dest {
		switch p := d.(type) {
		case *int64:
			v, ok := r.values[i].(int64)
			if !ok {
				return fmt.Errorf("fakeRow: value %d is %T, want int64", i, r.values[i])
			}
			*p = v
		case *time.Time:
			v, ok := r.values[i].(time.Time)
			if !ok {
				return fmt.Errorf("fakeRow: value %d is %T, want time.Time", i, r.values[i])
			}
			*p = v
		case *[]byte:
			switch v := r.values[i].(type) {
			case []byte:
				*p = append([]byte(nil), v...)
			case string:
				*p = []byte(v)
			case nil:
				*p = nil
			default:
				return fmt.Errorf("fakeRow: value %d is %T, want []byte", i, r.values[i])
			}
		default:
			return fmt.Errorf("fakeRow: unsupported destination %T", d)
		}
	}
	return nil
}

type fakeRunDB struct {
	queries   []string
	args      [][]any
	rows      []fakeRow
	execRows  int64
	execErr   error
	execCalls int
}

func (f *fakeRunDB) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	f.queries = append(f.queries, query)
	f.args = append(f.args, append([]any(nil), args...))
	f.execCalls++
	if f.execErr != nil {
		return nil, f.execErr
	}
	return fakeResult{rows: f.execRows}, nil
}

func (f *fakeRunDB) QueryRowContext(_ context.Context, query string, args ...any) rowScanner {
	f.queries = append(f.queries, query)
	f.args = append(f.args, append([]any(nil), args...))
	if len(f.rows) == 0 {
		return fakeRow{err: sql.ErrNoRows}
	}
	r := f.rows[0]
	f.rows = f.rows[1:]
	return r
}

func newTestRunStore(t *testing.T, db *fakeRunDB, at time.Time, opts ...RunOption) *RunStore {
	t.Helper()
	store, err := newRunStore(db, opts...)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return at }
	return store
}

func TestRunStoreAcquire(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	ttl := time.Minute
	expires := now.Add(ttl)
	const wantQuery = "INSERT INTO gobellim_runs (run_id, fence, lease_until, updated_at) VALUES (?, 1, ?, ?) " +
		"ON CONFLICT (run_id) DO UPDATE SET fence = gobellim_runs.fence + 1, " +
		"lease_until = EXCLUDED.lease_until, updated_at = EXCLUDED.updated_at " +
		"WHERE gobellim_runs.lease_until IS NULL OR gobellim_runs.lease_until <= ? " +
		"RETURNING fence, lease_until"

	t.Run("first and reacquire", func(t *testing.T) {
		db := &fakeRunDB{rows: []fakeRow{
			{values: []any{int64(1), expires}},
			{values: []any{int64(2), expires}},
		}}
		store := newTestRunStore(t, db, now)
		first, ok, err := store.Acquire(ctx, "run-1", "owner-a", ttl)
		if err != nil || !ok {
			t.Fatalf("first acquire ok=%v err=%v", ok, err)
		}
		if first != (flow.Lease{RunID: "run-1", Fence: 1, ExpiresAt: expires}) {
			t.Fatalf("first lease=%+v", first)
		}
		second, ok, err := store.Acquire(ctx, "run-1", "owner-b", ttl)
		if err != nil || !ok || second.Fence != 2 || second.RunID != "run-1" || !second.ExpiresAt.Equal(expires) {
			t.Fatalf("second lease=%+v ok=%v err=%v", second, ok, err)
		}
		if len(db.queries) != 2 || db.queries[0] != wantQuery || db.queries[1] != wantQuery {
			t.Fatalf("queries=%q", db.queries)
		}
		if len(db.args[0]) != 4 || db.args[0][0] != "run-1" {
			t.Fatalf("args=%v", db.args[0])
		}
		if got, ok := db.args[0][1].(time.Time); !ok || !got.Equal(expires) {
			t.Fatalf("lease_until arg=%v", db.args[0][1])
		}
		for i := 2; i <= 3; i++ {
			if got, ok := db.args[0][i].(time.Time); !ok || !got.Equal(now) {
				t.Fatalf("arg %d=%v, want %v", i, db.args[0][i], now)
			}
		}
	})

	t.Run("live lease", func(t *testing.T) {
		db := &fakeRunDB{} // QueryRow returns sql.ErrNoRows: the WHERE matched nothing.
		store := newTestRunStore(t, db, now)
		lease, ok, err := store.Acquire(ctx, "run-1", "owner-b", ttl)
		if err != nil || ok || lease != (flow.Lease{}) {
			t.Fatalf("contended acquire lease=%+v ok=%v err=%v", lease, ok, err)
		}
		if len(db.queries) != 1 || db.queries[0] != wantQuery {
			t.Fatalf("queries=%q", db.queries)
		}
	})

	t.Run("query error", func(t *testing.T) {
		boom := errors.New("database is down")
		db := &fakeRunDB{rows: []fakeRow{{err: boom}}}
		store := newTestRunStore(t, db, now)
		lease, ok, err := store.Acquire(ctx, "run-1", "owner", ttl)
		if ok || lease != (flow.Lease{}) || !errors.Is(err, boom) {
			t.Fatalf("acquire lease=%+v ok=%v err=%v", lease, ok, err)
		}
	})
}

func TestRunStoreAcquireCanceledContextDoesNotQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Unix(1_700_000_000, 0).UTC()
	db := &fakeRunDB{rows: []fakeRow{{values: []any{int64(1), now.Add(time.Minute)}}}}
	store := newTestRunStore(t, db, now)
	lease, ok, err := store.Acquire(ctx, "run-1", "owner", time.Minute)
	if ok || lease != (flow.Lease{}) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire lease=%+v ok=%v err=%v", lease, ok, err)
	}
	if len(db.queries) != 0 {
		t.Fatalf("canceled acquire issued %d queries", len(db.queries))
	}
}

func TestRunStoreAcquirePlaceholdersAndTable(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	expires := now.Add(time.Minute)
	placeholder := RunPlaceholder(func(i int) string { return fmt.Sprintf("$%d", i) })

	db := &fakeRunDB{rows: []fakeRow{{values: []any{int64(1), expires}}}}
	store := newTestRunStore(t, db, now, RunTable("custom_runs"), placeholder)
	if _, ok, err := store.Acquire(ctx, "run-1", "owner", time.Minute); err != nil || !ok {
		t.Fatalf("acquire ok=%v err=%v", ok, err)
	}
	wantAcquire := "INSERT INTO custom_runs (run_id, fence, lease_until, updated_at) VALUES ($1, 1, $2, $3) " +
		"ON CONFLICT (run_id) DO UPDATE SET fence = custom_runs.fence + 1, " +
		"lease_until = EXCLUDED.lease_until, updated_at = EXCLUDED.updated_at " +
		"WHERE custom_runs.lease_until IS NULL OR custom_runs.lease_until <= $4 " +
		"RETURNING fence, lease_until"
	if db.queries[0] != wantAcquire {
		t.Fatalf("acquire query=%q, want %q", db.queries[0], wantAcquire)
	}
	if strings.Contains(db.queries[0], "?") {
		t.Fatalf("postgres query still has ?: %q", db.queries[0])
	}

	saveDB := &fakeRunDB{execRows: 1}
	saveStore := newTestRunStore(t, saveDB, now, placeholder)
	lease := flow.Lease{RunID: "run-1", Fence: 1, ExpiresAt: expires}
	if err := saveStore.Save(ctx, "run-1", flow.RunRecord{Status: flow.Running}, lease); err != nil {
		t.Fatal(err)
	}
	wantSave := "UPDATE gobellim_runs SET record = $1, updated_at = $2 " +
		"WHERE run_id = $3 AND fence = $4 AND lease_until = $5 AND lease_until > $6"
	if saveDB.queries[0] != wantSave {
		t.Fatalf("save query=%q, want %q", saveDB.queries[0], wantSave)
	}
	if len(saveDB.args[0]) != 6 {
		t.Fatalf("save args=%v", saveDB.args[0])
	}
}

func TestRunStoreLoadMissing(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	db := &fakeRunDB{}
	store := newTestRunStore(t, db, now)
	rec, found, err := store.Load(ctx, "run-1")
	if err != nil || found || !reflect.DeepEqual(rec, flow.RunRecord{}) {
		t.Fatalf("missing load rec=%+v found=%v err=%v", rec, found, err)
	}
	const wantQuery = "SELECT record FROM gobellim_runs WHERE run_id = ? AND record IS NOT NULL"
	if len(db.queries) != 1 || db.queries[0] != wantQuery {
		t.Fatalf("queries=%q", db.queries)
	}
	if len(db.args[0]) != 1 || db.args[0][0] != "run-1" {
		t.Fatalf("args=%v", db.args[0])
	}
}

func fullRunRecord() flow.RunRecord {
	expires := time.Date(2030, 1, 2, 3, 4, 5, 6000, time.UTC)
	return flow.RunRecord{
		RunID:   "run-1",
		Flow:    "refund",
		Version: 3,
		Status:  flow.Suspended,
		State:   []byte(`{"OrderID":"o-1"}`),
		Cursor:  []flow.CursorFrame{{Container: "branch", Index: 2, Case: "manual", Iteration: 1}},
		Suspension: &flow.Suspension{
			Nonce:   "nonce-1",
			Version: 3,
			RunID:   "run-1",
			Cursor:  []flow.CursorFrame{{Index: 4}},
			Card: gobellim.ApprovalCard{
				RunID:     "run-1",
				Flow:      "refund",
				Step:      "approve",
				Tool:      "orders.refund",
				Operation: gobellim.OperationWrite,
				Args:      json.RawMessage(`{"amount":"<h1>"}`),
				Digest:    "digest-1",
				Reason:    "policy",
				Provenance: []gobellim.Provenance{{
					Arg:         "amount",
					Source:      "model",
					Integrity:   gobellim.Derived,
					Sensitivity: gobellim.Public,
				}},
				RequiredPermission: "refund:approve",
				FourEyes:           true,
				ExpiresAt:          expires,
			},
			ExpiresAt: expires,
			Requester: gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"ops", "admin"}},
			Proof:     []byte("signature"),
		},
		Error:     "boom",
		Fence:     7,
		UpdatedAt: time.Date(2030, 1, 1, 0, 0, 0, 123456000, time.UTC),
		Requester: gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"ops"}},
		Approver:  gobellim.Principal{UserID: "m-1", Tenant: "acme", Roles: []string{"manager"}},
	}
}

func TestRunStoreLoadRoundTrip(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	want := fullRunRecord()
	raw, err := marshalRecord(want)
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeRunDB{rows: []fakeRow{{values: []any{raw}}}}
	store := newTestRunStore(t, db, now)
	got, found, err := store.Load(ctx, "run-1")
	if err != nil || !found {
		t.Fatalf("load found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("roundtrip record=\n%+v\nwant\n%+v", got, want)
	}
	if !bytes.Equal(got.State, want.State) || len(got.Cursor) != 1 || got.Suspension == nil {
		t.Fatalf("roundtrip lost fields: %+v", got)
	}
}

func TestRunStoreLoadDeepCopy(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	want := fullRunRecord()
	raw, err := marshalRecord(want)
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeRunDB{rows: []fakeRow{
		{values: []any{raw}},
		{values: []any{raw}},
	}}
	store := newTestRunStore(t, db, now)
	first, found, err := store.Load(ctx, "run-1")
	if err != nil || !found {
		t.Fatalf("first load found=%v err=%v", found, err)
	}
	first.State[0] = 'X'
	first.Cursor[0].Index = 99
	first.Suspension.Card.Args[0] = 'X'
	first.Suspension.Proof[0] = 'X'
	first.Requester.Roles[0] = "mutated"

	second, found, err := store.Load(ctx, "run-1")
	if err != nil || !found {
		t.Fatalf("second load found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(second, want) {
		t.Fatalf("load aliased stored record: %+v", second)
	}
}

func TestRunStoreLoadInvalidJSON(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	db := &fakeRunDB{rows: []fakeRow{{values: []any{[]byte("{not json")}}}}
	store := newTestRunStore(t, db, now)
	rec, found, err := store.Load(ctx, "run-1")
	if err == nil || found || !reflect.DeepEqual(rec, flow.RunRecord{}) {
		t.Fatalf("invalid load rec=%+v found=%v err=%v", rec, found, err)
	}
	if errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("decode error looks like lease loss: %v", err)
	}
}

func TestRunStoreSave(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	lease := flow.Lease{RunID: "run-1", Fence: 4, ExpiresAt: now.Add(time.Minute)}
	rec := flow.RunRecord{
		RunID:     "rec-run-id",
		Flow:      "refund",
		Version:   2,
		Status:    flow.Running,
		State:     []byte(`{"Count":3}`),
		Cursor:    []flow.CursorFrame{{Index: 5}},
		Requester: gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"ops"}},
		Approver:  gobellim.Principal{UserID: "m-1", Tenant: "acme"},
	}
	db := &fakeRunDB{execRows: 1}
	store := newTestRunStore(t, db, now)
	if err := store.Save(ctx, "run-1", rec, lease); err != nil {
		t.Fatal(err)
	}
	const wantQuery = "UPDATE gobellim_runs SET record = ?, updated_at = ? " +
		"WHERE run_id = ? AND fence = ? AND lease_until = ? AND lease_until > ?"
	if len(db.queries) != 1 || db.queries[0] != wantQuery {
		t.Fatalf("queries=%q", db.queries)
	}
	if len(db.args) != 1 || db.execCalls != 1 {
		t.Fatalf("execCalls=%d args=%v", db.execCalls, db.args)
	}
	args := db.args[0]
	if len(args) != 6 {
		t.Fatalf("args=%v", args)
	}
	payload, ok := args[0].([]byte)
	if !ok {
		t.Fatalf("record payload type=%T", args[0])
	}
	var stored flow.RunRecord
	if err := json.Unmarshal(payload, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.RunID != "run-1" || stored.Fence != 4 || !stored.UpdatedAt.Equal(now) {
		t.Fatalf("stored identity=%+v", stored)
	}
	if stored.Flow != rec.Flow || stored.Version != rec.Version || stored.Status != rec.Status ||
		!bytes.Equal(stored.State, rec.State) || len(stored.Cursor) != 1 ||
		!reflect.DeepEqual(stored.Requester, rec.Requester) ||
		!reflect.DeepEqual(stored.Approver, rec.Approver) {
		t.Fatalf("stored record lost fields: %+v", stored)
	}
	if got, ok := args[1].(time.Time); !ok || !got.Equal(now) {
		t.Fatalf("updated_at arg=%v, want %v", args[1], now)
	}
	if args[2] != "run-1" {
		t.Fatalf("run id arg=%v", args[2])
	}
	if got, ok := args[3].(int64); !ok || got != 4 {
		t.Fatalf("fence arg=%v, want 4", args[3])
	}
	if got, ok := args[4].(time.Time); !ok || !got.Equal(lease.ExpiresAt) {
		t.Fatalf("lease expiry arg=%v, want %v", args[4], lease.ExpiresAt)
	}
	if got, ok := args[5].(time.Time); !ok || !got.Equal(now) {
		t.Fatalf("expiry compare arg=%v, want %v", args[5], now)
	}
}

func TestRunStoreSavePreservesRawArgsBytes(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	lease := flow.Lease{RunID: "run-1", Fence: 4, ExpiresAt: now.Add(time.Minute)}
	rec := fullRunRecord()
	saveDB := &fakeRunDB{execRows: 1}
	store := newTestRunStore(t, saveDB, now)
	if err := store.Save(ctx, "run-1", rec, lease); err != nil {
		t.Fatal(err)
	}
	payload, ok := saveDB.args[0][0].([]byte)
	if !ok {
		t.Fatalf("record payload type=%T", saveDB.args[0][0])
	}
	if !bytes.Contains(payload, []byte(`"args":{"amount":"<h1>"}`)) || bytes.Contains(payload, []byte(`\u003c`)) {
		t.Fatalf("record JSON escaped the raw args: %s", payload)
	}
	loadDB := &fakeRunDB{rows: []fakeRow{{values: []any{payload}}}}
	loadStore := newTestRunStore(t, loadDB, now)
	got, found, err := loadStore.Load(ctx, "run-1")
	if err != nil || !found {
		t.Fatalf("load found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(got.Suspension, rec.Suspension) {
		t.Fatalf("suspension changed across save/load: got=%+v want=%+v", got.Suspension, rec.Suspension)
	}
}

func TestRunStoreSaveRejectsLeaseLoss(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	good := flow.Lease{RunID: "run-1", Fence: 2, ExpiresAt: now.Add(time.Minute)}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name     string
		ctx      context.Context
		lease    flow.Lease
		rows     int64
		wantCtx  error
		wantExec bool
	}{
		{"mismatched run id", context.Background(), flow.Lease{RunID: "other", Fence: 2, ExpiresAt: good.ExpiresAt}, 1, nil, false},
		{"expired lease", context.Background(), flow.Lease{RunID: "run-1", Fence: 2, ExpiresAt: now}, 1, nil, false},
		{"canceled context", canceled, good, 1, context.Canceled, false},
		{"stale fence", context.Background(), flow.Lease{RunID: "run-1", Fence: 1, ExpiresAt: good.ExpiresAt}, 0, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeRunDB{execRows: tc.rows}
			store := newTestRunStore(t, db, now)
			err := store.Save(tc.ctx, "run-1", flow.RunRecord{Status: flow.Running}, tc.lease)
			if !errors.Is(err, flow.ErrLeaseLost) {
				t.Fatalf("err=%v, want ErrLeaseLost", err)
			}
			if tc.wantCtx != nil && !errors.Is(err, tc.wantCtx) {
				t.Fatalf("err=%v, want wrapping %v", err, tc.wantCtx)
			}
			if tc.wantExec {
				if len(db.queries) != 1 {
					t.Fatalf("queries=%d, want 1", len(db.queries))
				}
			} else if len(db.queries) != 0 {
				t.Fatalf("rejected save issued %d queries", len(db.queries))
			}
		})
	}
}

func TestRunStoreSaveRejectsInvalidJSON(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	lease := flow.Lease{RunID: "run-1", Fence: 1, ExpiresAt: now.Add(time.Minute)}
	rec := flow.RunRecord{
		Status: flow.Running,
		Suspension: &flow.Suspension{
			Card: gobellim.ApprovalCard{Args: json.RawMessage("{")},
		},
	}
	db := &fakeRunDB{execRows: 1}
	store := newTestRunStore(t, db, now)
	err := store.Save(ctx, "run-1", rec, lease)
	if err == nil {
		t.Fatal("expected a JSON encode error")
	}
	if errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("JSON error reported as lease loss: %v", err)
	}
	if len(db.queries) != 0 {
		t.Fatalf("invalid record was written: %q", db.queries)
	}
}

func TestRunStoreSaveExecError(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	lease := flow.Lease{RunID: "run-1", Fence: 1, ExpiresAt: now.Add(time.Minute)}
	boom := errors.New("database is down")
	db := &fakeRunDB{execErr: boom}
	store := newTestRunStore(t, db, now)
	if err := store.Save(ctx, "run-1", flow.RunRecord{Status: flow.Running}, lease); !errors.Is(err, boom) {
		t.Fatalf("err=%v, want %v", err, boom)
	}
}

func TestRunStoreRelease(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	lease := flow.Lease{RunID: "run-1", Fence: 2, ExpiresAt: now.Add(time.Minute)}
	const wantQuery = "UPDATE gobellim_runs SET lease_until = NULL, updated_at = ? WHERE run_id = ? AND fence = ?"

	t.Run("success", func(t *testing.T) {
		db := &fakeRunDB{execRows: 1}
		store := newTestRunStore(t, db, now)
		if err := store.Release(ctx, "run-1", lease); err != nil {
			t.Fatal(err)
		}
		if len(db.queries) != 1 || db.queries[0] != wantQuery {
			t.Fatalf("queries=%q", db.queries)
		}
		args := db.args[0]
		if len(args) != 3 {
			t.Fatalf("args=%v", args)
		}
		if got, ok := args[0].(time.Time); !ok || !got.Equal(now) {
			t.Fatalf("updated_at arg=%v, want %v", args[0], now)
		}
		if args[1] != "run-1" {
			t.Fatalf("run id arg=%v", args[1])
		}
		if got, ok := args[2].(int64); !ok || got != 2 {
			t.Fatalf("fence arg=%v, want 2", args[2])
		}
	})

	t.Run("stale fence", func(t *testing.T) {
		db := &fakeRunDB{execRows: 0}
		store := newTestRunStore(t, db, now)
		if err := store.Release(ctx, "run-1", lease); !errors.Is(err, flow.ErrLeaseLost) {
			t.Fatalf("err=%v, want ErrLeaseLost", err)
		}
		if len(db.queries) != 1 {
			t.Fatalf("queries=%d, want 1", len(db.queries))
		}
	})

	t.Run("wrong run id", func(t *testing.T) {
		db := &fakeRunDB{execRows: 1}
		store := newTestRunStore(t, db, now)
		wrong := lease
		wrong.RunID = "other"
		if err := store.Release(ctx, "run-1", wrong); !errors.Is(err, flow.ErrLeaseLost) {
			t.Fatalf("err=%v, want ErrLeaseLost", err)
		}
		if len(db.queries) != 0 {
			t.Fatalf("wrong run id issued %d queries", len(db.queries))
		}
	})

	t.Run("expired matching lease", func(t *testing.T) {
		db := &fakeRunDB{execRows: 1}
		store := newTestRunStore(t, db, now)
		expired := lease
		expired.ExpiresAt = now.Add(-time.Hour)
		if err := store.Release(ctx, "run-1", expired); err != nil {
			t.Fatalf("expired matching lease: %v", err)
		}
		if len(db.queries) != 1 {
			t.Fatalf("queries=%d, want 1", len(db.queries))
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		db := &fakeRunDB{execRows: 1}
		store := newTestRunStore(t, db, now)
		if err := store.Release(cctx, "run-1", lease); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if len(db.queries) != 0 {
			t.Fatalf("canceled release issued %d queries", len(db.queries))
		}
	})
}

func TestNewRunStoreValidation(t *testing.T) {
	if _, err := NewRunStore(nil); err == nil {
		t.Fatal("expected an error for a nil database")
	}
	if _, err := newRunStore(nil); err == nil {
		t.Fatal("expected an error for a nil database interface")
	}
	if _, err := newRunStore(&fakeRunDB{}, RunTable("runs; drop table users")); err == nil {
		t.Fatal("expected an error for an invalid table name")
	}
	if _, err := newRunStore(&fakeRunDB{}, RunPlaceholder(func(int) string { return "unsafe placeholder" })); err == nil {
		t.Fatal("expected an error for an invalid placeholder")
	}
	if _, err := newRunStore(&fakeRunDB{}, RunPlaceholder(nil)); err != nil {
		t.Fatalf("nil placeholder option must leave the default: %v", err)
	}
}

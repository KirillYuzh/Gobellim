package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/KirillYuzh/Gobellim/flow"
)

// rowScanner is the part of *sql.Row RunStore needs. The seam lets tests
// script rows without a live database.
type rowScanner interface {
	Scan(dest ...any) error
}

// runDB is the subset of *sql.DB RunStore needs.
type runDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) rowScanner
}

// sqlRunDB adapts *sql.DB to runDB.
type sqlRunDB struct{ db *sql.DB }

func (s sqlRunDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, query, args...)
}

func (s sqlRunDB) QueryRowContext(ctx context.Context, query string, args ...any) rowScanner {
	return s.db.QueryRowContext(ctx, query, args...)
}

const runPlaceholderCount = 6

// RunStore is a database/sql implementation of flow.RunStore. It keeps one
// workflow checkpoint per run in a table with lease and fencing columns.
//
// Acquire runs one statement that needs ON CONFLICT ... DO UPDATE ... WHERE ...
// RETURNING: PostgreSQL 9.5+ and SQLite 3.35+ (upsert from 3.24, RETURNING from
// 3.35). MySQL is not supported for run checkpoints. The table is the
// application's migration; see README.md for the PostgreSQL and SQLite schemas.
type RunStore struct {
	db          runDB
	table       string
	placeholder func(int) string
	now         func() time.Time
}

// RunOption configures a RunStore.
type RunOption func(*RunStore) error

// RunTable overrides the run table name. It must be a plain SQL identifier.
func RunTable(name string) RunOption {
	return func(s *RunStore) error {
		if !identRE.MatchString(name) {
			return fmt.Errorf("sqlstore: invalid table name %q", name)
		}
		s.table = name
		return nil
	}
}

// RunPlaceholder overrides the parameter placeholder for RunStore. It receives
// a 1-based parameter index and returns the text to emit; "?" is the default,
// "$%d" fits PostgreSQL.
func RunPlaceholder(fn func(int) string) RunOption {
	return func(s *RunStore) error {
		if fn != nil {
			for i := 1; i <= runPlaceholderCount; i++ {
				if p := fn(i); !placeholderRE.MatchString(p) {
					return fmt.Errorf("sqlstore: placeholder %d produced unsafe text %q", i, p)
				}
			}
			s.placeholder = fn
		}
		return nil
	}
}

// NewRunStore builds a RunStore over db.
func NewRunStore(db *sql.DB, opts ...RunOption) (*RunStore, error) {
	var rdb runDB
	if db != nil {
		rdb = sqlRunDB{db: db}
	}
	return newRunStore(rdb, opts...)
}

func newRunStore(db runDB, opts ...RunOption) (*RunStore, error) {
	s := &RunStore{
		db:          db,
		table:       "gobellim_runs",
		placeholder: func(int) string { return "?" },
		now:         time.Now,
	}
	for _, o := range opts {
		if err := o(s); err != nil {
			return nil, err
		}
	}
	if db == nil {
		return nil, fmt.Errorf("sqlstore: database is required")
	}
	return s, nil
}

// placeholders returns n validated placeholders for one statement.
func (s *RunStore) placeholders(n int) ([]string, error) {
	out := make([]string, n)
	for i := 1; i <= n; i++ {
		p := s.placeholder(i)
		if !placeholderRE.MatchString(p) {
			return nil, fmt.Errorf("sqlstore: placeholder %d produced unsafe text %q", i, p)
		}
		out[i-1] = p
	}
	return out, nil
}

// runTime normalizes a timestamp to UTC and microsecond precision. PostgreSQL
// TIMESTAMPTZ stores microseconds, so the lease equality check in Save must
// compare values a database has already rounded.
func runTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// marshalRecord encodes a RunRecord without HTML escaping. Suspension.Card.Args
// is a json.RawMessage whose bytes are covered by the suspension signature: a
// <hN> handle escaped to \u003c... would fail proof verification after Load.
func marshalRecord(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Acquire takes the exclusive lease of runID when no live lease exists. It is
// one atomic upsert: an existing live lease yields (zero, false, nil), a new or
// expired row increments fence and returns the lease. A canceled context returns
// ctx.Err() without issuing the statement.
func (s *RunStore) Acquire(ctx context.Context, runID, owner string, ttl time.Duration) (flow.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return flow.Lease{}, false, err
	}
	p, err := s.placeholders(4)
	if err != nil {
		return flow.Lease{}, false, err
	}
	now := runTime(s.now())
	expires := runTime(now.Add(ttl))
	query := fmt.Sprintf(
		"INSERT INTO %s (run_id, fence, lease_until, updated_at) VALUES (%s, 1, %s, %s) "+
			"ON CONFLICT (run_id) DO UPDATE SET fence = %s.fence + 1, "+
			"lease_until = EXCLUDED.lease_until, updated_at = EXCLUDED.updated_at "+
			"WHERE %s.lease_until IS NULL OR %s.lease_until <= %s "+
			"RETURNING fence, lease_until",
		s.table, p[0], p[1], p[2], s.table, s.table, s.table, p[3],
	) //nolint:gosec // table and placeholders are validated identifiers and tokens.
	var fence int64
	var leaseUntil time.Time
	err = s.db.QueryRowContext(ctx, query, runID, expires, now, now).Scan(&fence, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return flow.Lease{}, false, nil
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return flow.Lease{}, false, cerr
		}
		return flow.Lease{}, false, fmt.Errorf("sqlstore: acquire run %s: %w", runID, err)
	}
	if fence < 0 {
		return flow.Lease{}, false, fmt.Errorf("sqlstore: acquire run %s: negative fence %d", runID, fence)
	}
	return flow.Lease{RunID: runID, Fence: uint64(fence), ExpiresAt: runTime(leaseUntil)}, true, nil
}

// Load returns the stored record for runID. A row whose record is still NULL
// (the run was acquired but never saved) is missing, like an unknown run.
func (s *RunStore) Load(ctx context.Context, runID string) (flow.RunRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return flow.RunRecord{}, false, err
	}
	p, err := s.placeholders(1)
	if err != nil {
		return flow.RunRecord{}, false, err
	}
	query := fmt.Sprintf(
		"SELECT record FROM %s WHERE run_id = %s AND record IS NOT NULL",
		s.table, p[0],
	) //nolint:gosec // table and placeholder are validated identifiers and tokens.
	var raw []byte
	err = s.db.QueryRowContext(ctx, query, runID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return flow.RunRecord{}, false, nil
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return flow.RunRecord{}, false, cerr
		}
		return flow.RunRecord{}, false, fmt.Errorf("sqlstore: load run %s: %w", runID, err)
	}
	var rec flow.RunRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return flow.RunRecord{}, false, fmt.Errorf("sqlstore: decode run %s: %w", runID, err)
	}
	return rec, true, nil
}

// Save writes rec when lease is the current, unexpired lease of runID. A stale
// fence, expired lease, mismatched RunID, canceled context or zero affected
// rows wraps flow.ErrLeaseLost and writes nothing. The stored record carries
// runID, lease.Fence and the save time.
func (s *RunStore) Save(ctx context.Context, runID string, rec flow.RunRecord, lease flow.Lease) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", flow.ErrLeaseLost, err)
	}
	now := runTime(s.now())
	expires := runTime(lease.ExpiresAt)
	if lease.RunID != runID || !now.Before(expires) {
		return fmt.Errorf("%w: run %s", flow.ErrLeaseLost, runID)
	}
	rec.RunID = runID
	rec.Fence = lease.Fence
	rec.UpdatedAt = now
	payload, err := marshalRecord(rec)
	if err != nil {
		return fmt.Errorf("sqlstore: encode run %s: %w", runID, err)
	}
	p, err := s.placeholders(6)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(
		"UPDATE %s SET record = %s, updated_at = %s "+
			"WHERE run_id = %s AND fence = %s AND lease_until = %s AND lease_until > %s",
		s.table, p[0], p[1], p[2], p[3], p[4], p[5],
	) //nolint:gosec // table and placeholders are validated identifiers and tokens.
	res, err := s.db.ExecContext(ctx, query, payload, now, runID, int64(lease.Fence), expires, now) //nolint:gosec // G115: a wrapped fence is negative and matches no stored row.
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("%w: %w", flow.ErrLeaseLost, cerr)
		}
		return fmt.Errorf("sqlstore: save run %s: %w", runID, err)
	}
	if res == nil {
		return fmt.Errorf("sqlstore: save run %s: driver returned no result", runID)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlstore: save run %s: rows affected: %w", runID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: run %s", flow.ErrLeaseLost, runID)
	}
	return nil
}

// Release clears the lease when lease.Fence matches the current fence. An
// expired but still matching lease is cleared too; a mismatched RunID or stale
// fence wraps flow.ErrLeaseLost.
func (s *RunStore) Release(ctx context.Context, runID string, lease flow.Lease) error {
	if lease.RunID != runID {
		return fmt.Errorf("%w: run %s", flow.ErrLeaseLost, runID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := runTime(s.now())
	p, err := s.placeholders(3)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(
		"UPDATE %s SET lease_until = NULL, updated_at = %s WHERE run_id = %s AND fence = %s",
		s.table, p[0], p[1], p[2],
	) //nolint:gosec // table and placeholders are validated identifiers and tokens.
	res, err := s.db.ExecContext(ctx, query, now, runID, int64(lease.Fence)) //nolint:gosec // G115: a wrapped fence is negative and matches no stored row.
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("sqlstore: release run %s: %w", runID, err)
	}
	if res == nil {
		return fmt.Errorf("sqlstore: release run %s: driver returned no result", runID)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlstore: release run %s: rows affected: %w", runID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: run %s", flow.ErrLeaseLost, runID)
	}
	return nil
}

package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mistakenot/auto-watch/internal/model"
)

// OpenReadOnly opens an existing store for reading only. It never creates the
// file, never migrates and never writes, so `auto watch doctor` can inspect a
// store without changing it. A missing file is os.ErrNotExist (wrapped). A
// short busy timeout keeps the caller bounded when another process holds the
// store.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat sqlite db: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}
	return &Store{db: db}, nil
}

// IsBusy reports whether err is SQLite refusing a call because another
// process holds the store, as opposed to the store being broken.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// SchemaVersion returns the highest migration version recorded in the store.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return 0, fmt.Errorf("query schema version: %w", err)
	}
	return version, nil
}

// FailureReasonCounts counts the runs that failed at or after since, grouped
// by failure_reason. A failed run with no recorded reason is counted under
// "unknown".
func (s *Store) FailureReasonCounts(ctx context.Context, since time.Time) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(NULLIF(failure_reason, ''), 'unknown'), COUNT(*) FROM runs
	WHERE state = ? AND COALESCE(completed_at, started_at) >= ?
	GROUP BY 1`, string(model.RunFailed), formatTime(since))
	if err != nil {
		return nil, fmt.Errorf("query failure reason counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var reason string
		var count int
		if err := rows.Scan(&reason, &count); err != nil {
			return nil, fmt.Errorf("scan failure reason count: %w", err)
		}
		counts[reason] = count
	}
	return counts, rows.Err()
}

// OwedFireCounts counts the owed fires waiting across every Project, grouped
// by the reason each was owed.
func (s *Store) OwedFireCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT reason, COUNT(*) FROM owed_fires GROUP BY reason`)
	if err != nil {
		return nil, fmt.Errorf("query owed fire counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var reason string
		var count int
		if err := rows.Scan(&reason, &count); err != nil {
			return nil, fmt.Errorf("scan owed fire count: %w", err)
		}
		counts[reason] = count
	}
	return counts, rows.Err()
}

// Package store owns SQLite persistence for site records.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	ErrNotFound     = errors.New("store: site not found")
	ErrDuplicate    = errors.New("store: duplicate site id")
	ErrSchemaTooNew = errors.New("store: database schema is newer than this binary")
)

// Site is the persisted metadata for an uploaded site.
type Site struct {
	ID        string
	CreatedAt time.Time
	UpdatedAt time.Time
	ExpiresAt time.Time
	Permanent bool
	SizeBytes int64
	FileCount int
	Source    string // "api" or "web"
	// ContentGeneration is empty for an untagged tree (SQL NULL); otherwise
	// it is the 32-character lowercase hex operation ID of the installed tree.
	ContentGeneration string
}

// DB is a SQLite-backed store. It is safe for concurrent use.
type DB struct {
	db       *sql.DB
	dbParent string
}

// Open opens drop.db in an existing data directory and applies pending migrations.
func Open(dataDir string) (*DB, error) {
	path, err := filepath.Abs(filepath.Join(dataDir, "drop.db"))
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	dsn := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)",
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping SQLite: %w", err)
	}
	if err := migrate(db, migrations); err != nil {
		db.Close()
		return nil, err
	}
	// Do not reconcile filesystem evidence against a readable but uncheckpointed
	// SQLite decision. This barrier precedes update recovery and generic sweeps.
	if err := startupBarrier(db, filepath.Dir(path)); err != nil {
		db.Close()
		return nil, fmt.Errorf("startup durability barrier: %w", err)
	}
	return &DB{db: db, dbParent: filepath.Dir(path)}, nil
}

func startupBarrier(db *sql.DB, parent string) error {
	var journal string
	var syncMode int
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		return err
	}
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&syncMode); err != nil {
		return err
	}
	if journal != "wal" || syncMode != 2 {
		return fmt.Errorf("requires SQLite WAL/FULL (got %s/%d)", journal, syncMode)
	}
	var busy, frames, checkpointed int
	if err := db.QueryRow(`PRAGMA wal_checkpoint(FULL)`).Scan(&busy, &frames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || frames != checkpointed {
		return fmt.Errorf("incomplete WAL checkpoint (busy=%d, frames=%d, checkpointed=%d)", busy, frames, checkpointed)
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (d *DB) Close() error { return d.db.Close() }

func (d *DB) Ping(ctx context.Context) error { return d.db.PingContext(ctx) }

const siteColumns = "id, created_at, updated_at, expires_at, permanent, size_bytes, file_count, source, content_generation"

// Create inserts a temporary site, regardless of s.Permanent.
func (d *DB) Create(ctx context.Context, s Site) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO sites (id, created_at, updated_at, expires_at, permanent, size_bytes, file_count, source) VALUES (?, ?, ?, ?, 0, ?, ?, ?)`,
		s.ID, encodeTime(s.CreatedAt), encodeTime(s.UpdatedAt), encodeTime(s.ExpiresAt), s.SizeBytes, s.FileCount, s.Source)
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY {
		return ErrDuplicate
	}
	return err
}

func (d *DB) Get(ctx context.Context, id string) (Site, error) {
	s, err := scanSite(d.db.QueryRowContext(ctx, `SELECT `+siteColumns+` FROM sites WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	return s, err
}

func (d *DB) Touch(ctx context.Context, id string, updatedAt, expiresAt time.Time, size int64, files int) error {
	result, err := d.db.ExecContext(ctx, `UPDATE sites SET updated_at = ?, expires_at = ?, size_bytes = ?, file_count = ?
		WHERE id = ? AND NOT EXISTS (SELECT 1 FROM update_intents WHERE site_id = ?)`,
		encodeTime(updatedAt), encodeTime(expiresAt), size, files, id, id)
	return d.changedWithoutIntent(ctx, id, result, err)
}

// SetPermanent preserves the stored expiry when v is true, and replaces it
// with newExpiry when v is false.
func (d *DB) SetPermanent(ctx context.Context, id string, v bool, newExpiry time.Time) error {
	if v {
		result, err := d.db.ExecContext(ctx, `UPDATE sites SET permanent = 1 WHERE id = ?
			AND NOT EXISTS (SELECT 1 FROM update_intents WHERE site_id = ?)`, id, id)
		return d.changedWithoutIntent(ctx, id, result, err)
	}
	result, err := d.db.ExecContext(ctx, `UPDATE sites SET permanent = 0, expires_at = ? WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM update_intents WHERE site_id = ?)`, encodeTime(newExpiry), id, id)
	return d.changedWithoutIntent(ctx, id, result, err)
}

func (d *DB) Delete(ctx context.Context, id string) error {
	result, err := d.db.ExecContext(ctx, `DELETE FROM sites WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM update_intents WHERE site_id = ?)`, id, id)
	return d.changedWithoutIntent(ctx, id, result, err)
}

func (d *DB) changedWithoutIntent(ctx context.Context, id string, result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		var exists int
		checkErr := d.db.QueryRowContext(ctx, `SELECT 1 FROM update_intents WHERE site_id = ?`, id).Scan(&exists)
		if checkErr == nil {
			return ErrUpdateConflict
		}
		if !errors.Is(checkErr, sql.ErrNoRows) {
			return checkErr
		}
		return ErrNotFound
	}
	return err
}

// Expired returns nonpermanent site IDs whose expiry is at or before now.
func (d *DB) Expired(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM sites WHERE permanent = 0 AND expires_at <= ?`, encodeTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// IDs returns the IDs of all persisted rows for startup reconciliation.
func (d *DB) IDs(ctx context.Context) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM sites`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Counts returns counts of all persisted rows and the permanent subset.
func (d *DB) Counts(ctx context.Context) (active, permanent int, err error) {
	err = d.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(permanent), 0) FROM sites`).Scan(&active, &permanent)
	return
}

// Fixed-width fractional seconds preserve both precision and lexical order.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func encodeTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func scanSite(row interface{ Scan(...any) error }) (Site, error) {
	var s Site
	var created, updated, expires string
	var generation sql.NullString
	if err := row.Scan(&s.ID, &created, &updated, &expires, &s.Permanent, &s.SizeBytes, &s.FileCount, &s.Source, &generation); err != nil {
		return Site{}, err
	}
	if generation.Valid {
		s.ContentGeneration = generation.String
	}
	for _, ts := range []struct {
		column, text string
		dest         *time.Time
	}{
		{"created_at", created, &s.CreatedAt},
		{"updated_at", updated, &s.UpdatedAt},
		{"expires_at", expires, &s.ExpiresAt},
	} {
		t, err := time.Parse(time.RFC3339Nano, ts.text)
		if err != nil {
			return Site{}, fmt.Errorf("parse %s: %w", ts.column, err)
		}
		*ts.dest = t.UTC()
	}
	return s, nil
}

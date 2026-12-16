package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"nyx-drop/internal/slug"
)

var (
	ErrUpdateConflict       = errors.New("store: update generation or intent conflict")
	ErrUpdateOutcomeUnknown = errors.New("store: update decision durability unknown; reconcile after restart")
	ErrInvalidUpdateID      = errors.New("store: invalid site or operation ID")
)

// UpdatePhase is a durable decision, not a cleanup-progress indicator.
type UpdatePhase string

const (
	UpdatePrepared  UpdatePhase = "prepared"
	UpdateCommitted UpdatePhase = "committed"
)

// UpdateIntent identifies the sole pending replacement for a site. Empty
// ExpectedGeneration represents SQL NULL (the original untagged tree).
type UpdateIntent struct {
	SiteID             string
	OperationID        string
	ExpectedGeneration string
	Phase              UpdatePhase
}

// ValidUpdateOperationID requires 16 random bytes encoded as lowercase hex.
// The coordinator must generate these bytes cryptographically, never from an upload.
func ValidUpdateOperationID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range []byte(id) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validateUpdateIDs(siteID, opID, expected string) error {
	if !slug.Valid(siteID) || !ValidUpdateOperationID(opID) || (expected != "" && !ValidUpdateOperationID(expected)) || opID == expected {
		return ErrInvalidUpdateID
	}
	return nil
}

func nullableGeneration(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func affectedOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrUpdateConflict
	}
	return nil
}

// PrepareUpdate records the expected old generation before any live rename.
// A nil return means both SQLite's FULL commit and the DB-parent sync succeeded.
// ErrUpdateOutcomeUnknown means the coordinator must fence the site and restart
// for recovery; it must never start a live rename after this error.
func (d *DB) PrepareUpdate(ctx context.Context, siteID, operationID, expectedGeneration string) error {
	if err := validateUpdateIDs(siteID, operationID, expectedGeneration); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO update_intents (site_id, operation_id, expected_generation, phase)
  SELECT id, ?, ?, 'prepared' FROM sites
  WHERE id = ? AND content_generation IS ?
    AND NOT EXISTS (SELECT 1 FROM update_intents WHERE site_id = ?)
    AND NOT EXISTS (SELECT 1 FROM update_intents WHERE operation_id = ?)`,
		operationID, nullableGeneration(expectedGeneration), siteID, nullableGeneration(expectedGeneration), siteID, operationID)
	if err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			return fmt.Errorf("prepare SQL: %v; rollback: %w", err, errors.Join(ErrUpdateOutcomeUnknown, rollbackErr))
		}
		return fmt.Errorf("prepare SQL: %w", err)
	}
	if err := affectedOne(result, nil); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			return fmt.Errorf("prepare guard: %v; rollback: %w", err, errors.Join(ErrUpdateOutcomeUnknown, rollbackErr))
		}
		// An absent site is a 404; an existing site with a stale generation or
		// active intent is a conflict, never permission to overwrite that intent.
		var exists int
		queryErr := d.db.QueryRowContext(ctx, `SELECT 1 FROM sites WHERE id = ?`, siteID).Scan(&exists)
		if errors.Is(queryErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if queryErr != nil {
			return queryErr
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("prepare commit: %w", errors.Join(ErrUpdateOutcomeUnknown, err))
	}
	return d.syncDecisionParent()
}

// CommitUpdate atomically changes exactly one canonical site row and its
// matching prepared intent. Every zero-row guard rolls the transaction back;
// once Commit is attempted, any error is an UNKNOWN outcome until startup
// recovery, even if the just-committed values are readable in this process.
func (d *DB) CommitUpdate(ctx context.Context, siteID, operationID, expectedGeneration string, updatedAt, expiresAt time.Time, sizeBytes int64, fileCount int) error {
	if err := validateUpdateIDs(siteID, operationID, expectedGeneration); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE sites SET updated_at = ?, expires_at = ?, size_bytes = ?, file_count = ?, content_generation = ?
  WHERE id = ? AND content_generation IS ? AND EXISTS (
   SELECT 1 FROM update_intents WHERE site_id = ? AND operation_id = ? AND phase = 'prepared' AND expected_generation IS ?)`,
		encodeTime(updatedAt), encodeTime(expiresAt), sizeBytes, fileCount, operationID,
		siteID, nullableGeneration(expectedGeneration), siteID, operationID, nullableGeneration(expectedGeneration))
	if err := affectedOne(result, err); err != nil {
		return rollbackUpdate(tx, err)
	}
	result, err = tx.ExecContext(ctx, `UPDATE update_intents SET phase = 'committed'
  WHERE site_id = ? AND operation_id = ? AND phase = 'prepared' AND expected_generation IS ?`,
		siteID, operationID, nullableGeneration(expectedGeneration))
	if err := affectedOne(result, err); err != nil {
		return rollbackUpdate(tx, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("update commit: %w", errors.Join(ErrUpdateOutcomeUnknown, err))
	}
	return d.syncDecisionParent()
}

func rollbackUpdate(tx *sql.Tx, cause error) error {
	if err := tx.Rollback(); err != nil {
		return fmt.Errorf("update transaction: %v; rollback: %w", cause, errors.Join(ErrUpdateOutcomeUnknown, err))
	}
	return cause
}

// RetireUpdate removes only the matching committed intent after the losing
// tree is gone and the winning live path is durable. Unknown retirement means
// the coordinator must keep its work directory for startup reconciliation.
func (d *DB) RetireUpdate(ctx context.Context, siteID, operationID string) error {
	if err := validateUpdateIDs(siteID, operationID, ""); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM update_intents
  WHERE site_id = ? AND operation_id = ? AND phase = 'committed'
    AND EXISTS (SELECT 1 FROM sites WHERE id = ? AND content_generation = ?)`, siteID, operationID, siteID, operationID)
	if err := affectedOne(result, err); err != nil {
		return rollbackUpdate(tx, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("retire commit: %w", errors.Join(ErrUpdateOutcomeUnknown, err))
	}
	return d.syncDecisionParent()
}

// RetirePreparedUpdate removes a prepared intent only after the old live tree
// has been restored and synced. The canonical row must still hold the expected
// previous generation. A commit/retirement error is ambiguous and requires
// startup reconciliation, not same-process cleanup.
func (d *DB) RetirePreparedUpdate(ctx context.Context, siteID, operationID, expectedGeneration string) error {
	if err := validateUpdateIDs(siteID, operationID, expectedGeneration); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM update_intents
  WHERE site_id = ? AND operation_id = ? AND phase = 'prepared' AND expected_generation IS ?
    AND EXISTS (SELECT 1 FROM sites WHERE id = ? AND content_generation IS ?)`,
		siteID, operationID, nullableGeneration(expectedGeneration), siteID, nullableGeneration(expectedGeneration))
	if err := affectedOne(result, err); err != nil {
		return rollbackUpdate(tx, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("retire prepared commit: %w", errors.Join(ErrUpdateOutcomeUnknown, err))
	}
	return d.syncDecisionParent()
}

// syncDecisionParent is the live-path barrier following each durable SQLite
// decision. A failure leaves readable state that must not be trusted for cleanup.
func (d *DB) syncDecisionParent() error {
	dir, err := os.Open(d.dbParent)
	if err == nil {
		err = dir.Sync()
		err = errors.Join(err, dir.Close())
	}
	if err != nil {
		return fmt.Errorf("sync database parent: %w", errors.Join(ErrUpdateOutcomeUnknown, err))
	}
	return nil
}

func scanUpdateIntent(row interface{ Scan(...any) error }) (UpdateIntent, error) {
	var intent UpdateIntent
	var previous sql.NullString
	if err := row.Scan(&intent.SiteID, &intent.OperationID, &previous, &intent.Phase); err != nil {
		return UpdateIntent{}, err
	}
	if previous.Valid {
		intent.ExpectedGeneration = previous.String
	}
	if err := validateUpdateIDs(intent.SiteID, intent.OperationID, intent.ExpectedGeneration); err != nil {
		return UpdateIntent{}, fmt.Errorf("invalid persisted update intent: %w", err)
	}
	if intent.Phase != UpdatePrepared && intent.Phase != UpdateCommitted {
		return UpdateIntent{}, fmt.Errorf("invalid persisted update phase %q", intent.Phase)
	}
	return intent, nil
}

// GetUpdateIntent returns ErrNotFound when no intent exists for this site.
func (d *DB) GetUpdateIntent(ctx context.Context, siteID string) (UpdateIntent, error) {
	if !slug.Valid(siteID) {
		return UpdateIntent{}, ErrInvalidUpdateID
	}
	intent, err := scanUpdateIntent(d.db.QueryRowContext(ctx,
		`SELECT site_id, operation_id, expected_generation, phase FROM update_intents WHERE site_id = ?`, siteID))
	if errors.Is(err, sql.ErrNoRows) {
		return UpdateIntent{}, ErrNotFound
	}
	return intent, err
}

// ListUpdateIntents enumerates every durable intent for startup reconciliation.
func (d *DB) ListUpdateIntents(ctx context.Context) ([]UpdateIntent, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT site_id, operation_id, expected_generation, phase FROM update_intents ORDER BY site_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var intents []UpdateIntent
	for rows.Next() {
		intent, err := scanUpdateIntent(rows)
		if err != nil {
			return nil, err
		}
		intents = append(intents, intent)
	}
	return intents, rows.Err()
}

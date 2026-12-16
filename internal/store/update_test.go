package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

const testOperation = "0123456789abcdef0123456789abcdef"
const secondOperation = "fedcba9876543210fedcba9876543210"

func TestUpdateMigratesExistingSiteWithoutTagging(t *testing.T) {
	dir := t.TempDir()
	raw := rawDB(t, dir)
	body, err := migrations.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigration(raw, 1, string(body)); err != nil {
		t.Fatal(err)
	}
	old := fixture("preexisting")
	if _, err := raw.Exec(`INSERT INTO sites (id, created_at, updated_at, expires_at, permanent, size_bytes, file_count, source) VALUES (?, ?, ?, ?, 0, ?, ?, ?)`, old.ID, encodeTime(old.CreatedAt), encodeTime(old.UpdatedAt), encodeTime(old.ExpiresAt), old.SizeBytes, old.FileCount, old.Source); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	d := openStore(t, dir)
	assertSite(t, d, old)
	if got := scalar[int](t, d.db, "PRAGMA user_version"); got != 2 {
		t.Fatalf("migrated version = %d", got)
	}
}

func TestUpdateMigrationAndFreshRow(t *testing.T) {
	d := openStore(t, t.TempDir())
	if got := scalar[int](t, d.db, "PRAGMA user_version"); got != 2 {
		t.Fatalf("schema version = %d, want 2", got)
	}
	s := fixture("fresh")
	seed(t, d, s)
	assertSite(t, d, s)
	var generation sql.NullString
	if err := d.db.QueryRow(`SELECT content_generation FROM sites WHERE id = ?`, s.ID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if generation.Valid {
		t.Fatalf("new row generation = %q, want NULL", generation.String)
	}
	if _, err := d.db.Exec(`INSERT INTO update_intents(site_id, operation_id, expected_generation, phase) VALUES (?, ?, NULL, 'invalid')`, s.ID, testOperation); err == nil {
		t.Fatal("invalid phase accepted")
	}
	if _, err := d.db.Exec(`INSERT INTO update_intents(site_id, operation_id, expected_generation, phase) VALUES (?, ?, NULL, 'prepared')`, "nonexistent", testOperation); err == nil {
		t.Fatal("missing site FK accepted")
	}
}

func TestUpdateIntentPrepareCommitRetire(t *testing.T) {
	d := openStore(t, t.TempDir())
	old := fixture("update-me")
	old.Permanent = true
	seed(t, d, old)
	ctx := t.Context()
	if err := d.PrepareUpdate(ctx, old.ID, testOperation, ""); err != nil {
		t.Fatal(err)
	}
	intent, err := d.GetUpdateIntent(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if intent != (UpdateIntent{SiteID: old.ID, OperationID: testOperation, Phase: UpdatePrepared}) {
		t.Fatalf("intent = %+v", intent)
	}
	assertSite(t, d, old)
	updated := base.Add(2 * time.Hour)
	expires := updated.Add(time.Hour)
	if err := d.CommitUpdate(ctx, old.ID, testOperation, "", updated, expires, 77, 3); err != nil {
		t.Fatal(err)
	}
	old.UpdatedAt, old.ExpiresAt, old.SizeBytes, old.FileCount, old.ContentGeneration = updated, expires, 77, 3, testOperation
	assertSite(t, d, old)
	intent, err = d.GetUpdateIntent(ctx, old.ID)
	if err != nil || intent.Phase != UpdateCommitted {
		t.Fatalf("committed intent = %+v, %v", intent, err)
	}
	if err := d.RetireUpdate(ctx, old.ID, testOperation); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetUpdateIntent(ctx, old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retired intent: %v", err)
	}
	assertSite(t, d, old)
	if err := d.PrepareUpdate(ctx, old.ID, secondOperation, testOperation); err != nil {
		t.Fatal(err)
	}
	intents, err := d.ListUpdateIntents(ctx)
	if err != nil || len(intents) != 1 || intents[0].ExpectedGeneration != testOperation {
		t.Fatalf("intent list = %+v, %v", intents, err)
	}
}

func TestUpdateGuardsAndAtomicRollback(t *testing.T) {
	d := openStore(t, t.TempDir())
	old := fixture("guarded")
	seed(t, d, old)
	ctx := t.Context()
	if err := d.PrepareUpdate(ctx, old.ID, testOperation, ""); err != nil {
		t.Fatal(err)
	}
	for label, err := range map[string]error{
		"duplicate prepare":    d.PrepareUpdate(ctx, old.ID, secondOperation, ""),
		"wrong generation":     d.CommitUpdate(ctx, old.ID, testOperation, secondOperation, base, base, 1, 1),
		"wrong intent":         d.CommitUpdate(ctx, old.ID, secondOperation, "", base, base, 1, 1),
		"premature retirement": d.RetireUpdate(ctx, old.ID, testOperation),
	} {
		if !errors.Is(err, ErrUpdateConflict) {
			t.Errorf("%s = %v, want conflict", label, err)
		}
		assertSite(t, d, old)
	}
	// An inconsistent row fails the guarded transaction without changing the intent.
	if _, err := d.db.Exec(`UPDATE sites SET content_generation = ? WHERE id = ?`, secondOperation, old.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.CommitUpdate(ctx, old.ID, testOperation, "", base.Add(time.Minute), base, 5, 4); !errors.Is(err, ErrUpdateConflict) {
		t.Fatalf("stale row = %v", err)
	}
	intent, err := d.GetUpdateIntent(ctx, old.ID)
	if err != nil || intent.Phase != UpdatePrepared {
		t.Fatalf("intent after failed commit = %+v, %v", intent, err)
	}
	old.ContentGeneration = secondOperation
	assertSite(t, d, old)
	if _, err := d.db.Exec(`UPDATE sites SET content_generation = NULL WHERE id = ?`, old.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.CommitUpdate(ctx, old.ID, testOperation, "", base.Add(time.Minute), base, 5, 4); err != nil {
		t.Fatal(err)
	}
	if err := d.CommitUpdate(ctx, old.ID, testOperation, "", base, base, 2, 2); !errors.Is(err, ErrUpdateConflict) {
		t.Fatalf("repeat commit = %v", err)
	}
}

func TestUpdateRejectsInvalidIDsAndMissingRows(t *testing.T) {
	d := openStore(t, t.TempDir())
	seed(t, d, fixture("valid"))
	for _, id := range []string{"../valid", "a/b", "-start", "Mixed", strings.Repeat("a", 64)} {
		if err := d.PrepareUpdate(t.Context(), id, testOperation, ""); !errors.Is(err, ErrInvalidUpdateID) {
			t.Errorf("site id %q: %v", id, err)
		}
	}
	for _, op := range []string{"../escape", "ABCDEF0123456789ABCDEF0123456789", strings.Repeat("f", 31), strings.Repeat("f", 33)} {
		if err := d.PrepareUpdate(t.Context(), "valid", op, ""); !errors.Is(err, ErrInvalidUpdateID) {
			t.Errorf("operation id %q: %v", op, err)
		}
	}
	if err := d.PrepareUpdate(t.Context(), "missing", testOperation, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing site = %v", err)
	}
	if err := d.PrepareUpdate(t.Context(), "valid", testOperation, secondOperation); !errors.Is(err, ErrUpdateConflict) {
		t.Fatalf("wrong generation = %v", err)
	}
	if err := d.PrepareUpdate(t.Context(), "valid", testOperation, ""); err != nil {
		t.Fatal(err)
	}
	if err := d.PrepareUpdate(t.Context(), "valid", secondOperation, ""); !errors.Is(err, ErrUpdateConflict) {
		t.Fatalf("active intent = %v", err)
	}
}

func TestUpdateCommitBarrierFailureHasUnknownOutcome(t *testing.T) {
	d := openStore(t, t.TempDir())
	seed(t, d, fixture("barrier"))
	if err := d.PrepareUpdate(t.Context(), "barrier", testOperation, ""); err != nil {
		t.Fatal(err)
	}
	// A parent-directory sync failure after the SQLite commit cannot safely be
	// interpreted as rollback, even though the row is readable in this process.
	d.dbParent = "not-an-existing-directory"
	err := d.CommitUpdate(context.Background(), "barrier", testOperation, "", base.Add(time.Minute), base.Add(time.Hour), 4, 1)
	if !errors.Is(err, ErrUpdateOutcomeUnknown) {
		t.Fatalf("failed barrier = %v, want unknown", err)
	}
	if _, err := d.GetUpdateIntent(t.Context(), "barrier"); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRetirePreparedAfterRollback(t *testing.T) {
	d := openStore(t, t.TempDir())
	original := fixture("rollback")
	seed(t, d, original)
	if err := d.PrepareUpdate(t.Context(), original.ID, testOperation, ""); err != nil {
		t.Fatal(err)
	}
	if err := d.RetirePreparedUpdate(t.Context(), original.ID, testOperation, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetUpdateIntent(t.Context(), original.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("prepared intent not retired: %v", err)
	}
	assertSite(t, d, original)
	if err := d.PrepareUpdate(t.Context(), original.ID, secondOperation, ""); err != nil {
		t.Fatal(err)
	}
	// A stale expected generation must never remove recovery evidence.
	if err := d.RetirePreparedUpdate(t.Context(), original.ID, secondOperation, testOperation); !errors.Is(err, ErrUpdateConflict) {
		t.Fatalf("stale prepared retirement = %v", err)
	}
	if _, err := d.GetUpdateIntent(t.Context(), original.ID); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateIntentSurvivesRestartAndOperationIsUnique(t *testing.T) {
	dir := t.TempDir()
	d := openStore(t, dir)
	seed(t, d, fixture("one"), fixture("two"))
	if err := d.PrepareUpdate(t.Context(), "one", testOperation, ""); err != nil {
		t.Fatal(err)
	}
	if err := d.PrepareUpdate(t.Context(), "two", testOperation, ""); !errors.Is(err, ErrUpdateConflict) {
		t.Fatalf("duplicate operation ID = %v, want conflict", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d = openStore(t, dir)
	intents, err := d.ListUpdateIntents(t.Context())
	if err != nil || len(intents) != 1 || intents[0].Phase != UpdatePrepared {
		t.Fatalf("prepared after restart = %+v, %v", intents, err)
	}
	if err := d.CommitUpdate(t.Context(), "one", testOperation, "", base.Add(time.Minute), base.Add(time.Hour), 3, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d = openStore(t, dir)
	got, err := d.Get(t.Context(), "one")
	if err != nil || got.ContentGeneration != testOperation || got.SizeBytes != 3 {
		t.Fatalf("committed site after restart = %+v, %v", got, err)
	}
	intents, err = d.ListUpdateIntents(t.Context())
	if err != nil || len(intents) != 1 || intents[0].Phase != UpdateCommitted {
		t.Fatalf("committed after restart = %+v, %v", intents, err)
	}
}

func TestUpdatePrepareBarrierFailureHasUnknownOutcome(t *testing.T) {
	d := openStore(t, t.TempDir())
	seed(t, d, fixture("prepare-barrier"))
	d.dbParent = "not-an-existing-directory"
	err := d.PrepareUpdate(t.Context(), "prepare-barrier", testOperation, "")
	if !errors.Is(err, ErrUpdateOutcomeUnknown) {
		t.Fatalf("failed prepare barrier = %v, want unknown", err)
	}
	intent, err := d.GetUpdateIntent(t.Context(), "prepare-barrier")
	if err != nil || intent.Phase != UpdatePrepared {
		t.Fatalf("prepared evidence = %+v, %v", intent, err)
	}
}

func TestUpdateIntentFencesLegacyMutations(t *testing.T) {
	d := openStore(t, t.TempDir())
	original := fixture("fenced")
	seed(t, d, original)
	if err := d.PrepareUpdate(t.Context(), original.ID, testOperation, ""); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		for label, err := range map[string]error{
			"Touch":        d.Touch(t.Context(), original.ID, base, base, 0, 0),
			"SetPermanent": d.SetPermanent(t.Context(), original.ID, true, base),
			"Delete":       d.Delete(t.Context(), original.ID),
		} {
			if !errors.Is(err, ErrUpdateConflict) {
				t.Errorf("%s while intent exists: %v", label, err)
			}
		}
		assertSite(t, d, original)
	}
	check()
	if err := d.CommitUpdate(t.Context(), original.ID, testOperation, "", base, base.Add(time.Hour), original.SizeBytes, original.FileCount); err != nil {
		t.Fatal(err)
	}
	original.ContentGeneration = testOperation
	check()
}

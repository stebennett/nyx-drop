package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"nyx-drop/internal/store"
)

const siteID = "amber-otter-abc123"
const opID = "0123456789abcdef0123456789abcdef"

func fixture(t *testing.T) (*Coordinator, *store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := os.Mkdir(filepath.Join(dir, "sites"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := db.Create(context.Background(), store.Site{ID: siteID, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour), SizeBytes: 3, FileCount: 1, Source: "api"}); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "sites", siteID)
	if err := os.Mkdir(live, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "index.html"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New(db, dir)
	if err != nil {
		t.Fatal(err)
	}
	return c, db, dir
}

func TestCommittedRetirementUncertaintyBlocksSameProcess(t *testing.T) {
	c, db, dir := fixture(t)
	stage := filepath.Join(dir, "tmp", "upload-test", "tree")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "index.html"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	c.RetireCommitted = func(context.Context, string, string) error { return errors.New("defer cleanup") }
	if _, err := c.Replace(context.Background(), siteID, stage, 3, 1, func() time.Time { return time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC) }, time.Hour); err != nil {
		t.Fatal(err)
	}
	c.RetireCommitted = func(ctx context.Context, id, op string) error {
		if err := db.RetireUpdate(ctx, id, op); err != nil {
			return err
		}
		return store.ErrUpdateOutcomeUnknown // simulate a failed return/barrier after durable decision
	}
	if err := c.Settle(context.Background(), siteID); !errors.Is(err, store.ErrUpdateOutcomeUnknown) {
		t.Fatalf("retirement error=%v", err)
	}
	if err := c.Settle(context.Background(), siteID); !errors.Is(err, store.ErrUpdateOutcomeUnknown) {
		t.Fatalf("same-process retry after ambiguous retirement=%v", err)
	}
	if _, err := db.GetUpdateIntent(context.Background(), siteID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retirement did not commit: %v", err)
	}
	winner, err := db.Get(context.Background(), siteID)
	if err != nil || winner.ContentGeneration == "" || winner.SizeBytes != 3 || winner.FileCount != 1 {
		t.Fatalf("known committed row: %+v %v", winner, err)
	}
	if stamp := c.Stamp(siteID); !c.Current(siteID, stamp) {
		t.Fatal("known committed winner fenced by uncertain cleanup")
	}
	if b, err := os.ReadFile(filepath.Join(c.live(siteID), "index.html")); err != nil || string(b) != "new" {
		t.Fatalf("known committed bytes=%q %v", b, err)
	}
	second := filepath.Join(dir, "tmp", "upload-again", "tree")
	if err := os.MkdirAll(second, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "index.html"), []byte("third"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Replace(context.Background(), siteID, second, 5, 1, func() time.Time { return winner.UpdatedAt.Add(time.Minute) }, time.Hour); !errors.Is(err, store.ErrUpdateOutcomeUnknown) {
		t.Fatalf("same-process mutation after ambiguous retirement=%v", err)
	}
	c, db = restartRecovery(t, db, dir)
	if err := c.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRecoveredRevision(t, c, db, winner, "new")
	if err := c.Recover(context.Background()); err != nil {
		t.Fatalf("second restart recovery: %v", err)
	}
}

func TestUnknownPublicStampsDoNotGrowFenceState(t *testing.T) {
	c, _, _ := fixture(t)
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("unknown-animal-%06d", i)
		if stamp := c.Stamp(id); stamp != 0 || !c.Current(id, stamp) {
			t.Fatalf("unexpected stamp for absent site %s", id)
		}
	}
	if len(c.fences) != 0 {
		t.Fatalf("public lookups allocated %d fence entries", len(c.fences))
	}
	c.begin(siteID)
	if stamp := c.Stamp(siteID); stamp&1 == 0 {
		t.Fatal("mutation did not fence site")
	}
}

func TestRecoveryAtSwapCuts(t *testing.T) {
	for _, cut := range []string{"prepared", "saved-old", "installed-new", "committed"} {
		t.Run(cut, func(t *testing.T) {
			c, db, dir := fixture(t)
			ctx := context.Background()
			live := filepath.Join(dir, "sites", siteID)
			op := filepath.Join(dir, "updates", siteID, opID)
			if err := os.MkdirAll(op, 0700); err != nil {
				t.Fatal(err)
			}
			next := filepath.Join(op, "new")
			backup := filepath.Join(op, "old")
			if err := os.Mkdir(next, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(next, "index.html"), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(next, ".nyx-generation"), []byte(opID), 0600); err != nil {
				t.Fatal(err)
			}
			if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
				t.Fatal(err)
			}
			if cut != "prepared" {
				if err := os.Rename(live, backup); err != nil {
					t.Fatal(err)
				}
			}
			if cut == "installed-new" || cut == "committed" {
				if err := os.Rename(next, live); err != nil {
					t.Fatal(err)
				}
			}
			if cut == "committed" {
				if err := db.CommitUpdate(ctx, siteID, opID, "", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), 3, 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			var err error
			db, err = store.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			c, err = New(db, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.Recover(ctx); err != nil {
				t.Fatalf("second recovery: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(live, "index.html"))
			if err != nil {
				t.Fatal(err)
			}
			want := "old"
			if cut == "committed" {
				want = "new"
			}
			if string(data) != want {
				t.Fatalf("live = %q, want %q", data, want)
			}
			row, err := db.Get(ctx, siteID)
			if err != nil {
				t.Fatal(err)
			}
			if cut == "committed" && row.ContentGeneration != opID || cut != "committed" && row.ContentGeneration != "" {
				t.Fatalf("generation = %q", row.ContentGeneration)
			}
			if _, err := db.GetUpdateIntent(ctx, siteID); err != store.ErrNotFound {
				t.Fatalf("intent: %v", err)
			}
		})
	}
}

func TestReplaceRollbackAfterEachRenameAndSync(t *testing.T) {
	for _, cut := range []string{"save-old-rename", "save-old-sync", "install-new-rename", "install-new-sync"} {
		t.Run(cut, func(t *testing.T) {
			c, db, dir := fixture(t)
			ctx := context.Background()
			before, err := db.Get(ctx, siteID)
			if err != nil {
				t.Fatal(err)
			}
			staging := filepath.Join(dir, "tmp", "upload-test", "tree")
			if err := os.MkdirAll(staging, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(staging, "index.html"), []byte("replacement"), 0600); err != nil {
				t.Fatal(err)
			}
			originalRename, originalSync := c.Rename, c.Sync
			var oldSaved, newInstalled bool
			c.Rename = func(src, dst string) error {
				if src == c.live(siteID) && cut == "save-old-rename" {
					return errors.New("injected rename error")
				}
				if filepath.Base(src) == "new" && cut == "install-new-rename" {
					return errors.New("injected rename error")
				}
				err := originalRename(src, dst)
				if err == nil && src == c.live(siteID) {
					oldSaved = true
				}
				if err == nil && filepath.Base(src) == "new" {
					newInstalled = true
				}
				return err
			}
			failed := false
			c.Sync = func(path string) error {
				if !failed && cut == "save-old-sync" && oldSaved || !failed && cut == "install-new-sync" && newInstalled {
					failed = true
					return errors.New("injected sync error")
				}
				return originalSync(path)
			}
			_, err = c.Replace(ctx, siteID, staging, 11, 1, func() time.Time { return before.UpdatedAt.Add(time.Minute) }, time.Hour)
			if err == nil {
				t.Fatal("expected failure")
			}
			after, err := db.Get(ctx, siteID)
			if err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("metadata changed: %+v vs %+v", after, before)
			}
			b, err := os.ReadFile(filepath.Join(c.live(siteID), "index.html"))
			if err != nil || string(b) != "old" {
				t.Fatalf("rollback bytes=%q err=%v", b, err)
			}
			if _, err := db.GetUpdateIntent(ctx, siteID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("intent=%v", err)
			}
			if err := c.Recover(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRestartReconcilesInterruptedRename(t *testing.T) {
	for _, cut := range []string{"after-save", "after-install"} {
		t.Run(cut, func(t *testing.T) {
			c, db, dir := fixture(t)
			ctx := context.Background()
			stage := filepath.Join(dir, "tmp", "upload-test", "tree")
			if err := os.MkdirAll(stage, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stage, "index.html"), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			original := c.Rename
			crashed := false
			c.Rename = func(src, dst string) error {
				err := original(src, dst)
				if err == nil && (cut == "after-save" && src == c.live(siteID) || cut == "after-install" && filepath.Base(src) == "new") {
					crashed = true
					panic("simulated process stop")
				}
				return err
			}
			func() {
				defer func() {
					if !crashed || recover() == nil {
						t.Error("did not stop at cut")
					}
				}()
				_, _ = c.Replace(ctx, siteID, stage, 3, 1, func() time.Time { return time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC) }, time.Hour)
			}()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			restarted, err := New(reopened, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			if err := restarted.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(restarted.live(siteID), "index.html"))
			if err != nil || string(b) != "old" {
				t.Fatalf("recovered=%q %v", b, err)
			}
			row, err := reopened.Get(ctx, siteID)
			if err != nil || row.ContentGeneration != "" {
				t.Fatalf("row=%+v %v", row, err)
			}
		})
	}
}

func TestReplaceRejectsNonStagingSource(t *testing.T) {
	c, db, _ := fixture(t)
	ctx := context.Background()
	before, _ := db.Get(ctx, siteID)
	_, err := c.Replace(ctx, siteID, c.live(siteID), 3, 1, func() time.Time { return before.UpdatedAt }, time.Hour)
	if err == nil {
		t.Fatal("live tree accepted as staging")
	}
	after, _ := db.Get(ctx, siteID)
	if after != before {
		t.Fatal("rejected source modified metadata")
	}
}

func TestReplaceSamplesCommitTimeAfterSwap(t *testing.T) {
	c, db, dir := fixture(t)
	stage := filepath.Join(dir, "tmp", "upload-test", "tree")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "index.html"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	calls := 0
	row, err := c.Replace(context.Background(), siteID, stage, 3, 1, func() time.Time { calls++; return start.Add(time.Duration(calls) * time.Minute) }, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !row.UpdatedAt.Equal(start.Add(2*time.Minute)) || !row.ExpiresAt.Equal(start.Add(62*time.Minute)) {
		t.Fatalf("clock samples=%d row=%+v", calls, row)
	}
	stored, err := db.Get(context.Background(), siteID)
	if err != nil || stored != row {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
}

func TestCommittedRecoveryAcceptsPartiallyRemovedBackup(t *testing.T) {
	c, db, dir := fixture(t)
	ctx := context.Background()
	work := c.work(siteID, opID)
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(work, "new")
	backup := filepath.Join(work, "old")
	if err := os.Mkdir(next, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(next, "index.html"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(next, Marker), []byte(opID), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(c.live(siteID), backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, c.live(siteID)); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if err := db.CommitUpdate(ctx, siteID, opID, "", at, at.Add(time.Hour), 3, 1); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(backup, "index.html")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted, err := New(reopened, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Recover(ctx); err != nil {
		t.Fatalf("idempotent committed cleanup: %v", err)
	}
	row, err := reopened.Get(ctx, siteID)
	if err != nil || row.ContentGeneration != opID || row.SizeBytes != 3 || row.FileCount != 1 || !row.UpdatedAt.Equal(at) || !row.ExpiresAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("committed metadata changed: %+v %v", row, err)
	}
	if _, err := reopened.GetUpdateIntent(ctx, siteID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("committed intent not retired: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(c.live(siteID), "index.html"))
	if err != nil || string(b) != "new" {
		t.Fatalf("committed winner=%q %v", b, err)
	}
	if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup retained: %v", err)
	}
}

func TestRecoveryRefusesSymlinkInPrivateStaging(t *testing.T) {
	c, _, dir := fixture(t)
	outside := filepath.Join(dir, "keep")
	if err := os.WriteFile(outside, []byte("evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	work := c.work(siteID, opID)
	if err := os.MkdirAll(filepath.Join(work, "new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "new", "link")); err != nil {
		t.Fatal(err)
	}
	if err := c.Recover(context.Background()); err == nil {
		t.Fatal("unsafe staging accepted")
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "evidence" {
		t.Fatalf("outside changed: %q %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(work, "new", "link")); err != nil {
		t.Fatalf("evidence removed: %v", err)
	}
}

// restartRecovery closes SQLite and reopens the same volume as startup does;
// it intentionally does not invoke any deferred coordinator cleanup.
func restartRecovery(t *testing.T, db *store.DB, dir string) (*Coordinator, *store.DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c, err := New(reopened, dir)
	if err != nil {
		t.Fatal(err)
	}
	return c, reopened
}

func assertRecoveredRevision(t *testing.T, c *Coordinator, db *store.DB, want store.Site, bytes string) {
	t.Helper()
	ctx := context.Background()
	row, err := db.Get(ctx, siteID)
	if err != nil || row != want {
		t.Fatalf("row=%+v err=%v; want %+v", row, err, want)
	}
	got, err := os.ReadFile(filepath.Join(c.live(siteID), "index.html"))
	if err != nil || string(got) != bytes {
		t.Fatalf("live bytes=%q err=%v; want %q", got, err, bytes)
	}
	if _, err := db.GetUpdateIntent(ctx, siteID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("intent remains: %v", err)
	}
}

func TestPreparedRecoveryAfterRollbackCutsAndPartialStaging(t *testing.T) {
	for _, cut := range []string{"moved-new-back", "restored-old", "partially-removed-new"} {
		t.Run(cut, func(t *testing.T) {
			c, db, dir := fixture(t)
			ctx := context.Background()
			before, err := db.Get(ctx, siteID)
			if err != nil {
				t.Fatal(err)
			}
			work := c.work(siteID, opID)
			if err := os.MkdirAll(work, 0700); err != nil {
				t.Fatal(err)
			}
			next, backup, live := filepath.Join(work, "new"), filepath.Join(work, "old"), c.live(siteID)
			if err := os.Mkdir(next, 0700); err != nil {
				t.Fatal(err)
			}
			for name, data := range map[string]string{"index.html": "new", Marker: opID} {
				if err := os.WriteFile(filepath.Join(next, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
				t.Fatal(err)
			}
			if cut != "partially-removed-new" {
				// The rollback has already moved installed new back to staging.
				if err := os.Rename(live, backup); err != nil {
					t.Fatal(err)
				}
			}
			if cut == "restored-old" {
				if err := os.Rename(backup, live); err != nil {
					t.Fatal(err)
				}
			}
			if cut == "partially-removed-new" {
				// A prior cleanup may have deleted even the losing marker.
				for _, name := range []string{Marker, "index.html"} {
					if err := os.Remove(filepath.Join(next, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			c, db = restartRecovery(t, db, dir)
			if err := c.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			assertRecoveredRevision(t, c, db, before, "old")
			if _, err := os.Lstat(next); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("losing staging remains: %v", err)
			}
			if err := c.Recover(ctx); err != nil {
				t.Fatalf("idempotent recovery: %v", err)
			}
			assertRecoveredRevision(t, c, db, before, "old")
		})
	}
}

func TestRestartDuringRuntimeRollbackRenames(t *testing.T) {
	for _, cut := range []string{"after-move-new-back", "after-restore-old"} {
		t.Run(cut, func(t *testing.T) {
			c, db, dir := fixture(t)
			ctx := context.Background()
			before, err := db.Get(ctx, siteID)
			if err != nil {
				t.Fatal(err)
			}
			stage := filepath.Join(dir, "tmp", "upload-rollback", "tree")
			if err := os.MkdirAll(stage, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stage, "index.html"), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			originalRename, originalSync := c.Rename, c.Sync
			installed, syncFailed, stopped := false, false, false
			var installedParent string
			c.Rename = func(src, dst string) error {
				err := originalRename(src, dst)
				if err != nil {
					return err
				}
				if filepath.Base(src) == "new" && dst == c.live(siteID) {
					installed = true
					installedParent = filepath.Dir(src)
				}
				if installed && (cut == "after-move-new-back" && filepath.Base(dst) == "new" || cut == "after-restore-old" && filepath.Base(src) == "old" && dst == c.live(siteID)) {
					stopped = true
					panic("simulated stop during rollback")
				}
				return nil
			}
			c.Sync = func(path string) error {
				if installed && !syncFailed && path == installedParent {
					// The post-install parent sync fails once and starts rollback.
					syncFailed = true
					return syscall.ENOSPC
				}
				return originalSync(path)
			}
			func() {
				defer func() {
					if !stopped || recover() == nil {
						t.Error("did not stop at rollback cut")
					}
				}()
				_, _ = c.Replace(ctx, siteID, stage, 3, 1, func() time.Time { return before.UpdatedAt.Add(time.Minute) }, time.Hour)
			}()
			if !syncFailed {
				t.Fatal("post-install sync fault did not occur")
			}
			c, db = restartRecovery(t, db, dir)
			if err := c.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			assertRecoveredRevision(t, c, db, before, "old")
			if err := c.Recover(ctx); err != nil {
				t.Fatalf("idempotent rollback recovery: %v", err)
			}
		})
	}
}

func TestRollbackFailureRetainsFenceAndEvidenceUntilRestart(t *testing.T) {
	c, db, dir := fixture(t)
	ctx := context.Background()
	before, err := db.Get(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, "tmp", "upload-failed-rollback", "tree")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "index.html"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	original := c.Rename
	installFailed, rollbackFailed := false, false
	c.Rename = func(src, dst string) error {
		if dst == c.live(siteID) && filepath.Base(src) == "new" {
			installFailed = true
			return syscall.ENOSPC
		}
		if dst == c.live(siteID) && filepath.Base(src) == "old" {
			rollbackFailed = true
			return syscall.ENOSPC
		}
		return original(src, dst)
	}
	_, err = c.Replace(ctx, siteID, stage, 3, 1, func() time.Time { return before.UpdatedAt.Add(time.Minute) }, time.Hour)
	if !installFailed || !rollbackFailed || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("install fault=%v rollback fault=%v error=%v", installFailed, rollbackFailed, err)
	}
	if stamp := c.Stamp(siteID); c.Current(siteID, stamp) || stamp&1 == 0 {
		t.Fatalf("failed rollback exposed live site (stamp %d)", stamp)
	}
	if err := c.Settle(ctx, siteID); !errors.Is(err, store.ErrUpdateOutcomeUnknown) {
		t.Fatalf("same-process settlement after failed rollback=%v", err)
	}
	row, err := db.Get(ctx, siteID)
	if err != nil || row != before {
		t.Fatalf("failed rollback changed row: %+v %v", row, err)
	}
	intent, err := db.GetUpdateIntent(ctx, siteID)
	if err != nil || intent.Phase != store.UpdatePrepared {
		t.Fatalf("prepared evidence lost: %+v %v", intent, err)
	}
	backup := filepath.Join(c.work(siteID, intent.OperationID), "old", "index.html")
	if got, err := os.ReadFile(backup); err != nil || string(got) != "old" {
		t.Fatalf("old backup lost: %q %v", got, err)
	}
	c, db = restartRecovery(t, db, dir)
	if err := c.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	assertRecoveredRevision(t, c, db, before, "old")
}

func TestCommittedRecoveryMissingLiveFailsClosed(t *testing.T) {
	c, db, dir := fixture(t)
	ctx := context.Background()
	before, err := db.Get(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	work := c.work(siteID, opID)
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	next, backup := filepath.Join(work, "new"), filepath.Join(work, "old")
	if err := os.Mkdir(next, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(next, Marker), []byte(opID), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(c.live(siteID), backup); err != nil {
		t.Fatal(err)
	}
	// The installed winner vanished before startup; neither backup nor staging
	// may be promoted on the strength of a committed row.
	if err := os.RemoveAll(next); err != nil {
		t.Fatal(err)
	}
	at := before.UpdatedAt.Add(time.Minute)
	if err := db.CommitUpdate(ctx, siteID, opID, "", at, at.Add(2*time.Hour), 99, 2); err != nil {
		t.Fatal(err)
	}
	c, db = restartRecovery(t, db, dir)
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.Recover(ctx); err == nil {
			t.Fatal("missing committed tree accepted")
		}
		if b, err := os.ReadFile(filepath.Join(backup, "index.html")); err != nil || string(b) != "old" {
			t.Fatalf("backup lost: %q %v", b, err)
		}
		if _, err := os.Lstat(next); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing staged tree reappeared: %v", err)
		}
		row, err := db.Get(ctx, siteID)
		if err != nil || row.ContentGeneration != opID || row.SizeBytes != 99 || row.FileCount != 2 || row.CreatedAt != before.CreatedAt || row.Source != before.Source || row.Permanent != before.Permanent || !row.ExpiresAt.Equal(at.Add(2*time.Hour)) {
			t.Fatalf("committed metadata changed: %+v %v", row, err)
		}
		intent, err := db.GetUpdateIntent(ctx, siteID)
		if err != nil || intent.Phase != store.UpdateCommitted {
			t.Fatalf("commit intent lost: %+v %v", intent, err)
		}
	}
}

func TestPreparedRecoveryWrongMarkerFailsClosed(t *testing.T) {
	c, db, dir := fixture(t)
	ctx := context.Background()
	before, err := db.Get(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	work := c.work(siteID, opID)
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(c.live(siteID), filepath.Join(work, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "old", Marker), []byte(opID), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "new", Marker), []byte(opID), 0600); err != nil {
		t.Fatal(err)
	}
	c, db = restartRecovery(t, db, dir)
	if err := c.Recover(ctx); err == nil || !strings.Contains(err.Error(), "unexpected generation marker") {
		t.Fatalf("prepared phase accepted wrong backup marker or failed for wrong reason: %v", err)
	}
	if _, err := os.Lstat(c.live(siteID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected live tree: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(work, "old", "index.html")); err != nil {
		t.Fatalf("backup removed: %v", err)
	}
	row, err := db.Get(ctx, siteID)
	if err != nil || row != before {
		t.Fatalf("prepared metadata changed: %+v %v", row, err)
	}
	if _, err := db.GetUpdateIntent(ctx, siteID); err != nil {
		t.Fatalf("prepared intent removed: %v", err)
	}
}

func TestCommittedRecoveryWrongMarkerFailsClosed(t *testing.T) {
	c, db, dir := fixture(t)
	ctx := context.Background()
	before, err := db.Get(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	work := c.work(siteID, opID)
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(work, "old")
	if err := os.Rename(c.live(siteID), backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.live(siteID), 0700); err != nil {
		t.Fatal(err)
	}
	wrong := "abcdef0123456789abcdef0123456789"
	if err := os.WriteFile(filepath.Join(c.live(siteID), Marker), []byte(wrong), 0600); err != nil {
		t.Fatal(err)
	}
	at := before.UpdatedAt.Add(time.Minute)
	if err := db.CommitUpdate(ctx, siteID, opID, "", at, at.Add(time.Hour), 7, 2); err != nil {
		t.Fatal(err)
	}
	c, db = restartRecovery(t, db, dir)
	if err := c.Recover(ctx); err == nil || !strings.Contains(err.Error(), "generation mismatch") {
		t.Fatalf("committed phase accepted wrong marker or failed for wrong reason: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(backup, "index.html")); err != nil || string(got) != "old" {
		t.Fatalf("backup lost: %q %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(c.live(siteID), Marker)); err != nil || string(got) != wrong {
		t.Fatalf("suspect live tree changed: %q %v", got, err)
	}
	row, err := db.Get(ctx, siteID)
	if err != nil || row.ContentGeneration != opID || row.SizeBytes != 7 || row.FileCount != 2 || row.CreatedAt != before.CreatedAt || !row.UpdatedAt.Equal(at) {
		t.Fatalf("committed row changed: %+v %v", row, err)
	}
	if intent, err := db.GetUpdateIntent(ctx, siteID); err != nil || intent.Phase != store.UpdateCommitted {
		t.Fatalf("intent lost: %+v %v", intent, err)
	}
}

func TestPrePrepareOrphanCleanupDoesNotTouchLive(t *testing.T) {
	c, db, dir := fixture(t)
	before, err := db.Get(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	work := c.work(siteID, opID)
	if err := os.MkdirAll(filepath.Join(work, "new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "new", "partial"), []byte("abandoned"), 0600); err != nil {
		t.Fatal(err)
	}
	c, db = restartRecovery(t, db, dir)
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.Recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertRecoveredRevision(t, c, db, before, "old")
		if _, err := os.Lstat(work); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan work remains: %v", err)
		}
	}
}

func TestReplaceENOSPCBeforeAndAfterPrepare(t *testing.T) {
	for _, cut := range []string{"stage-sync", "save-old-rename"} {
		t.Run(cut, func(t *testing.T) {
			c, db, dir := fixture(t)
			ctx := context.Background()
			before, err := db.Get(ctx, siteID)
			if err != nil {
				t.Fatal(err)
			}
			stage := filepath.Join(dir, "tmp", "upload-enospc", "tree")
			if err := os.MkdirAll(stage, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stage, "index.html"), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			hit := false
			if cut == "stage-sync" {
				original := c.Sync
				c.Sync = func(path string) error {
					if !hit && filepath.Base(path) == "index.html" && filepath.Base(filepath.Dir(path)) == "new" {
						hit = true
						return syscall.ENOSPC
					}
					return original(path)
				}
			} else {
				original := c.Rename
				c.Rename = func(src, dst string) error {
					if !hit && src == c.live(siteID) {
						hit = true
						return syscall.ENOSPC
					}
					return original(src, dst)
				}
			}
			_, err = c.Replace(ctx, siteID, stage, 3, 1, func() time.Time { return before.UpdatedAt.Add(time.Minute) }, time.Hour)
			if !hit || !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("fault reached=%v, error=%v; want ENOSPC", hit, err)
			}
			c, db = restartRecovery(t, db, dir)
			if err := c.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			assertRecoveredRevision(t, c, db, before, "old")
		})
	}
}

func TestRecoveryRefusesWrongTreeWithoutDeletingBackup(t *testing.T) {
	c, db, dir := fixture(t)
	ctx := context.Background()
	op := filepath.Join(dir, "updates", siteID, opID)
	if err := os.MkdirAll(op, 0700); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareUpdate(ctx, siteID, opID, ""); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "sites", siteID)
	backup := filepath.Join(op, "old")
	if err := os.Rename(live, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(live, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, ".nyx-generation"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Recover(ctx); err == nil {
		t.Fatal("wrong tree accepted")
	}
	if got, err := os.ReadFile(filepath.Join(backup, "index.html")); err != nil || string(got) != "old" {
		t.Fatalf("backup lost: %q %v", got, err)
	}
}

package reaper

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"nyx-drop/internal/clock"
	"nyx-drop/internal/lock"
	"nyx-drop/internal/metrics"
	"nyx-drop/internal/store"
)

const idOne = "quiet-otter-abc123"
const idTwo = "brave-bear-def456"

func setup(t *testing.T) (*Reaper, *store.DB, *clock.Fake, *metrics.Metrics, *bytes.Buffer, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := clock.NewFake(time.Date(2026, 7, 9, 10, 0, 0, 0, time.UTC))
	m := metrics.New(prometheus.NewRegistry())
	logs := new(bytes.Buffer)
	r := New(Deps{Store: db, DataDir: dir, Clock: clk, Locks: &lock.Sites{}, Metrics: m, Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	return r, db, clk, m, logs, dir
}
func site(t *testing.T, db *store.DB, dir, id string, expires time.Time, permanent bool) {
	t.Helper()
	ctx := context.Background()
	row := store.Site{ID: id, CreatedAt: expires.Add(-time.Hour), UpdatedAt: expires.Add(-time.Hour), ExpiresAt: expires, SizeBytes: 4, FileCount: 1, Source: "api"}
	if err := db.Create(ctx, row); err != nil {
		t.Fatal(err)
	}
	if permanent {
		if err := db.SetPermanent(ctx, id, true, expires); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "sites", id), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sites", id, "index.html"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
}
func missing(t *testing.T, db *store.DB, dir, id string) {
	t.Helper()
	if _, err := db.Get(context.Background(), id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("row %s: %v", id, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sites", id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tree %s: %v", id, err)
	}
}
func TestExpiryBoundaryAndPermanent(t *testing.T) {
	r, db, clk, m, logs, dir := setup(t)
	end := clk.Now().Add(time.Minute)
	site(t, db, dir, idOne, end, false)
	site(t, db, dir, idTwo, end, true)
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	clk.SetNow(end.Add(-time.Nanosecond))
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(context.Background(), idOne); err != nil {
		t.Fatal(err)
	}
	clk.SetNow(end)
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing(t, db, dir, idOne)
	if _, err := db.Get(context.Background(), idTwo); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.SitesReaped); got != 1 {
		t.Errorf("reaped=%v", got)
	}
	if got := testutil.ToFloat64(m.SitesActive); got != 1 {
		t.Errorf("active=%v", got)
	}
	if got := testutil.ToFloat64(m.SitesPermanent); got != 1 {
		t.Errorf("permanent=%v", got)
	}
	if !strings.Contains(logs.String(), `"site":"`+idOne+`"`) {
		t.Errorf("missing lifecycle id: %s", logs)
	}
}
func TestRecheckUnderLockAndRowBeforeTree(t *testing.T) {
	r, db, clk, _, _, dir := setup(t)
	site(t, db, dir, idOne, clk.Now(), false)
	r.beforeSite = func(id string) {
		if err := db.SetPermanent(context.Background(), id, true, clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sites", idOne)); err != nil {
		t.Fatal(err)
	}
	r.beforeSite = nil
	if err := db.SetPermanent(context.Background(), idOne, false, clk.Now()); err != nil {
		t.Fatal(err)
	}
	r.removeTree = func(path string) error {
		if _, err := db.Get(context.Background(), idOne); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("row still present while removing tree: %v", err)
		}
		return os.RemoveAll(path)
	}
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing(t, db, dir, idOne)
}
func TestRescueWinsUnderSharedSiteLock(t *testing.T) {
	r, db, clk, _, _, dir := setup(t)
	site(t, db, dir, idOne, clk.Now(), false)
	candidate := make(chan struct{})
	resume := make(chan struct{})
	r.beforeSite = func(string) { close(candidate); <-resume }
	unlock := r.locks.Lock(idOne)
	done := make(chan error, 1)
	go func() { done <- r.Sweep(context.Background()) }()
	<-candidate // Candidate was queried before the admin rescue.
	if err := db.SetPermanent(context.Background(), idOne, true, clk.Now()); err != nil {
		unlock()
		t.Fatal(err)
	}
	close(resume)
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if row, err := db.Get(context.Background(), idOne); err != nil || !row.Permanent {
		t.Fatalf("rescued row = %+v, %v", row, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sites", idOne)); err != nil {
		t.Fatal(err)
	}
}

func TestFailedCleanupContinues(t *testing.T) {
	r, db, clk, m, logs, dir := setup(t)
	site(t, db, dir, idOne, clk.Now(), false)
	site(t, db, dir, idTwo, clk.Now(), false)
	r.removeTree = func(path string) error {
		if filepath.Base(path) == idOne {
			return errors.New("disk failure")
		}
		return os.RemoveAll(path)
	}
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(context.Background(), idOne); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("failed cleanup row: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sites", idOne)); err != nil {
		t.Fatal(err)
	}
	missing(t, db, dir, idTwo)
	if got := testutil.ToFloat64(m.ReapErrors); got != 1 {
		t.Errorf("errors=%v", got)
	}
	if !strings.Contains(logs.String(), "disk failure") || !strings.Contains(logs.String(), idOne) {
		t.Errorf("missing error log: %s", logs)
	}
	// Restart's orphan sweep can remove the leftover tree.
	r.removeTree = os.RemoveAll
	if err := r.Startup(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing(t, db, dir, idOne)
}
func TestSweepQueryFailureIsCounted(t *testing.T) {
	r, db, _, m, logs, _ := setup(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Sweep(context.Background()); err == nil {
		t.Fatal("expected expired query error")
	}
	if got := testutil.ToFloat64(m.ReapErrors); got != 1 {
		t.Fatalf("errors=%v, want one", got)
	}
	if !strings.Contains(logs.String(), "query expired sites") {
		t.Fatalf("missing query error log: %s", logs)
	}
}

func TestStartupOrderingAndRecoveryGuard(t *testing.T) {
	r, db, clk, _, _, dir := setup(t)
	site(t, db, dir, idOne, clk.Now(), false)
	if err := os.MkdirAll(filepath.Join(dir, "updates", idOne, "operation"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "updates", idOne, "operation", "old"), []byte("backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.Startup(context.Background()); err == nil {
		t.Fatal("expected fail-closed without recovery")
	}
	if _, err := db.Get(context.Background(), idOne); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "updates", idOne, "operation", "old")); err != nil {
		t.Fatal(err)
	}
	r.recoverUpdates = func(context.Context) error {
		if _, err := db.Get(context.Background(), idOne); err != nil {
			t.Fatal(err)
		}
		return errors.New("unresolved prepared intent")
	}
	if err := r.Startup(context.Background()); err == nil {
		t.Fatal("expected recovery failure")
	}
	if _, err := db.Get(context.Background(), idOne); err != nil {
		t.Fatal(err)
	}
	// A recovery implementation can settle its own private namespace before sweeps.
	r.recoverUpdates = func(context.Context) error { return os.RemoveAll(filepath.Join(dir, "updates", idOne)) }
	if err := r.Startup(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing(t, db, dir, idOne)
}
func TestRestartReconcilesStagingOrphansAndMissingRows(t *testing.T) {
	r, db, clk, m, _, dir := setup(t)
	site(t, db, dir, idOne, clk.Now().Add(time.Hour), false)
	site(t, db, dir, idTwo, clk.Now().Add(time.Hour), false)
	if err := os.RemoveAll(filepath.Join(dir, "sites", idTwo)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sites", "unused-wolf-abc123"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tmp", "upload-stale", "tree"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := r.Startup(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing(t, db, dir, idTwo)
	for _, path := range []string{filepath.Join(dir, "sites", "unused-wolf-abc123"), filepath.Join(dir, "tmp", "upload-stale")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale %s: %v", path, err)
		}
	}
	if got := testutil.ToFloat64(m.SitesActive); got != 1 {
		t.Errorf("active=%v", got)
	}
	// Reopen using the same storage and a later clock, simulating a pod restart.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	clk.Advance(2 * time.Hour)
	r.store = next
	if err := r.Startup(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing(t, next, dir, idOne)
	if err := r.Startup(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestSettleFailureSkipsOneSiteAndClockRecheck(t *testing.T) {
	r, db, clk, m, logs, dir := setup(t)
	site(t, db, dir, idOne, clk.Now(), false)
	site(t, db, dir, idTwo, clk.Now(), false)
	r.settleUpdate = func(_ context.Context, id string) error {
		if id == idOne {
			return errors.New("unresolved intent")
		}
		return db.Touch(context.Background(), id, clk.Now(), clk.Now().Add(time.Hour), 4, 1)
	}
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.ReapErrors); got != 1 {
		t.Errorf("errors=%v", got)
	}
	for _, id := range []string{idOne, idTwo} {
		if _, err := db.Get(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "sites", id)); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(logs.String(), "unresolved intent") {
		t.Errorf("missing log: %s", logs)
	}
}

func TestUnsafeTreePreservedWithoutPartialCleanup(t *testing.T) {
	r, db, clk, m, _, dir := setup(t)
	site(t, db, dir, idOne, clk.Now(), false)
	tree := filepath.Join(dir, "sites", idOne)
	target := filepath.Join(dir, "outside")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(tree, "later-link")); err != nil {
		t.Fatal(err)
	}
	if err := r.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(context.Background(), idOne); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("row: %v", err)
	}
	for _, path := range []string{filepath.Join(tree, "index.html"), target} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if got := testutil.ToFloat64(m.ReapErrors); got != 1 {
		t.Errorf("errors=%v", got)
	}
}

func TestTickerExpiresAfterStart(t *testing.T) {
	r, db, clk, _, _, dir := setup(t)
	site(t, db, dir, idOne, clk.Now().Add(time.Hour), false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx, time.Millisecond); close(done) }()
	clk.Advance(2 * time.Hour)
	deadline := time.After(2 * time.Second)
	for {
		if _, err := db.Get(context.Background(), idOne); errors.Is(err, store.ErrNotFound) {
			break
		}
		select {
		case <-deadline:
			t.Fatal("ticker did not reap")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
	if _, err := os.Stat(filepath.Join(dir, "sites", idOne)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree: %v", err)
	}
}

func TestStartupRefusesUnsafeOrphan(t *testing.T) {
	r, _, _, _, _, dir := setup(t)
	if err := os.MkdirAll(filepath.Join(dir, "sites"), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "outside")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "sites", "bad-link-abc123")); err != nil {
		t.Fatal(err)
	}
	if err := r.Startup(context.Background()); err == nil {
		t.Fatal("expected unsafe orphan rejection")
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "keep" {
		t.Fatalf("target changed: %q %v", b, err)
	}
}

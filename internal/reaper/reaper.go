// Package reaper reconciles create/delete crash debris at startup and removes
// expired sites periodically. The private update namespace is never swept here.
package reaper

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"nyx-drop/internal/clock"
	"nyx-drop/internal/lock"
	"nyx-drop/internal/metrics"
	"nyx-drop/internal/slug"
	"nyx-drop/internal/store"
)

// Deps shares mutation locks with the HTTP handlers. RecoverUpdates must settle
// every durable update intent before startup sweeps; until PUT is implemented,
// a nonempty private namespace fails closed rather than being treated as tmp.
// SettleUpdate is invoked under the site lock before each expiry decision.
type Deps struct {
	Store          *store.DB
	DataDir        string
	Clock          clock.Clock
	Locks          *lock.Sites
	Metrics        *metrics.Metrics
	Logger         *slog.Logger
	RecoverUpdates func(context.Context) error
	SettleUpdate   func(context.Context, string) error
}

type Reaper struct {
	store          *store.DB
	dataDir        string
	clock          clock.Clock
	locks          *lock.Sites
	metrics        *metrics.Metrics
	logger         *slog.Logger
	recoverUpdates func(context.Context) error
	settleUpdate   func(context.Context, string) error
	removeTree     func(string) error
	beforeSite     func(string) // test-only pause between candidate query and site lock
}

func New(d Deps) *Reaper {
	return &Reaper{store: d.Store, dataDir: d.DataDir, clock: d.Clock, locks: d.Locks, metrics: d.Metrics, logger: d.Logger,
		recoverUpdates: d.RecoverUpdates, settleUpdate: d.SettleUpdate, removeTree: safeRemoveTree}
}

// Startup must finish before the HTTP listener/readiness or periodic ticker.
// A recovery error prevents every generic removal and expiry pass.
func (r *Reaper) Startup(ctx context.Context) error {
	if err := r.initDirs(); err != nil {
		return err
	}
	if r.recoverUpdates != nil {
		if err := r.recoverUpdates(ctx); err != nil {
			return fmt.Errorf("recover updates: %w", err)
		}
	} else if err := r.requireNoUpdates(); err != nil {
		return err
	}
	if err := r.reconcile(ctx); err != nil {
		return err
	}
	return r.Sweep(ctx)
}

// Run ticks until cancellation; callers must have successfully run Startup first.
func (r *Reaper) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = r.Sweep(ctx) // Sweep reports and counts non-cancellation errors.
		}
	}
}

// Sweep rechecks each candidate under the per-site lock. Failures on one site
// are logged and counted without preventing remaining sites from expiring.
func (r *Reaper) Sweep(ctx context.Context) error {
	ids, err := r.store.Expired(ctx, r.clock.Now().UTC())
	if err != nil {
		if ctx.Err() == nil {
			r.failed("query expired sites", "", err)
		}
		return fmt.Errorf("query expired sites: %w", err)
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !slug.Valid(id) {
			r.failed("invalid expired site ID", id, errors.New("invalid site ID"))
			continue
		}
		if r.beforeSite != nil {
			r.beforeSite(id)
		}
		func() {
			unlock := r.locks.Lock(id)
			defer unlock()
			if r.settleUpdate != nil {
				if err := r.settleUpdate(ctx, id); err != nil {
					r.failed("settle update before reap", id, err)
					return
				}
			} else if err := r.requireNoSiteUpdate(id); err != nil {
				r.failed("unresolved update before reap", id, err)
				return
			}
			row, err := r.store.Get(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				return
			}
			if err != nil {
				r.failed("reload site before reap", id, err)
				return
			}
			if row.Permanent || r.clock.Now().Before(row.ExpiresAt) {
				return
			}
			// SQLite is authoritative: first make new lookups fail, then clean files.
			if err := r.store.Delete(ctx, id); err != nil {
				r.failed("delete expired site row", id, err)
				return
			}
			r.metrics.SitesReaped.Inc()
			r.logger.Info("site reaped", "site", id)
			path := filepath.Join(r.dataDir, "sites", id)
			if err := r.removeTree(path); err != nil {
				r.failed("remove expired site tree", id, err)
			}
		}()
	}
	if err := r.RefreshCounts(ctx); err != nil {
		if ctx.Err() == nil {
			r.failed("refresh site gauges", "", err)
		}
		return err
	}
	return nil
}

// RefreshCounts replaces gauges from SQLite, never from approximate deltas.
func (r *Reaper) RefreshCounts(ctx context.Context) error {
	if err := r.metrics.RefreshSiteCounts(ctx, r.store); err != nil {
		return fmt.Errorf("count sites: %w", err)
	}
	return nil
}

func (r *Reaper) failed(event, id string, err error) {
	r.metrics.ReapErrors.Inc()
	r.logger.Error(event, "site", id, "error", err)
}

func (r *Reaper) initDirs() error {
	for _, name := range []string{"sites", "tmp", "updates"} {
		path := filepath.Join(r.dataDir, name)
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create %s: %w", name, err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a real directory", name)
		}
	}
	mounts, err := mountedPaths()
	if err != nil {
		return fmt.Errorf("inspect storage mounts: %w", err)
	}
	return validateStorage(r.dataDir, mounts)
}

// Publishing and recovery require DB, tmp and sites on one filesystem. A
// bind mount can have the same device number, so check topology as well.
func validateStorage(dataDir string, mounts map[string]bool) error {
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	base, err := os.Lstat(root)
	if err != nil {
		return err
	}
	dev := base.Sys().(*syscall.Stat_t).Dev
	for _, name := range []string{"sites", "tmp", "updates"} {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Dev != dev {
			return fmt.Errorf("%s is not a same-filesystem directory", name)
		}
		for point := range mounts {
			if point == path || strings.HasPrefix(point, path+string(os.PathSeparator)) {
				return fmt.Errorf("mount beneath site storage: %s", point)
			}
		}
	}
	return nil
}

func (r *Reaper) requireNoUpdates() error {
	path := filepath.Join(r.dataDir, "updates")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("update namespace is not a real directory")
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("private updates require recovery before sweeps")
	}
	return nil
}
func (r *Reaper) requireNoSiteUpdate(id string) error {
	path := filepath.Join(r.dataDir, "updates", id)
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("private site update requires settlement")
}

// reconcile runs only after all update intents were settled. It never traverses
// the private update namespace, and refuses unexpected entry types and IDs.
func (r *Reaper) reconcile(ctx context.Context) error {
	tmp := filepath.Join(r.dataDir, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "upload-") && !strings.HasPrefix(name, "dl-") {
			return fmt.Errorf("unexpected tmp entry %q", name)
		}
		if err := r.removeTree(filepath.Join(tmp, name)); err != nil {
			return fmt.Errorf("clean stale staging %q: %w", name, err)
		}
	}
	ids, err := r.store.IDs(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	live := make(map[string]bool, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !slug.Valid(id) {
			return fmt.Errorf("invalid stored site ID %q", id)
		}
		live[id] = true
		path := filepath.Join(r.dataDir, "sites", id)
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			unlock := r.locks.Lock(id)
			// Recheck under lock: a concurrent create must not be mistaken for a
			// missing-content row. Startup normally has no other active writers.
			_, err = os.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) {
				err = r.store.Delete(ctx, id)
				if err == nil {
					r.logger.Info("missing site tree removed", "site", id)
				}
			}
			unlock()
			if err != nil {
				return fmt.Errorf("reconcile missing site %s: %w", id, err)
			}
		} else if err != nil {
			return fmt.Errorf("inspect site %s: %w", id, err)
		} else if !info.IsDir() {
			return fmt.Errorf("site %s is not a real directory", id)
		}
	}
	entries, err = os.ReadDir(filepath.Join(r.dataDir, "sites"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := entry.Name()
		if !slug.Valid(id) {
			return fmt.Errorf("invalid orphan site ID %q", id)
		}
		if live[id] {
			continue
		}
		unlock := r.locks.Lock(id)
		_, err = r.store.Get(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			err = r.removeTree(filepath.Join(r.dataDir, "sites", id))
			if err == nil {
				r.logger.Info("orphan site tree removed", "site", id)
			}
		}
		unlock()
		if err != nil {
			return fmt.Errorf("reconcile orphan site %s: %w", id, err)
		}
	}
	return nil
}

// SafeRemoveTree removes app-owned debris only after validating every descendant.
// The parent must already be a verified private storage directory.
func SafeRemoveTree(path string) error { return safeRemoveTree(path) }

// safeRemoveTree refuses symlinks, special entries and mount crossings before
// removal; it never follows a link outside app-owned storage. If it fails,
// startup stops and the remaining evidence stays available for inspection.
func safeRemoveTree(path string) error {
	// /proc/self/mountinfo uses canonical absolute paths even when DATA_DIR
	// was supplied relative to the process working directory.
	parentPath, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	parentPath, err = filepath.Abs(parentPath)
	if err != nil {
		return err
	}
	path = filepath.Join(parentPath, filepath.Base(path))
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !parent.IsDir() {
		return fmt.Errorf("unsafe parent %s", filepath.Dir(path))
	}
	dev := parent.Sys().(*syscall.Stat_t).Dev
	mounts, err := mountedPaths()
	if err != nil {
		return fmt.Errorf("inspect mount topology: %w", err)
	}
	// Validate the entire tree before removing anything, so an unexpected
	// symlink or mount cannot cause partial cleanup of recovery evidence.
	if err := validateEntry(path, info, dev, mounts); err != nil {
		return err
	}
	return removeEntry(path, dev, mounts)
}

func validateEntry(path string, info os.FileInfo, dev uint64, mounts map[string]bool) error {
	if mounts[path] {
		return fmt.Errorf("mounted entry at %s", path)
	}
	if err := validateType(path, info, dev); err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			child := filepath.Join(path, entry.Name())
			current, err := os.Lstat(child)
			if err != nil {
				return err
			}
			if err := validateEntry(child, current, dev, mounts); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateType(path string, info os.FileInfo, dev uint64) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev != dev {
		return fmt.Errorf("unsafe mount or file at %s", path)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("unsafe entry at %s", path)
	}
	return nil
}

func removeEntry(path string, dev uint64, mounts map[string]bool) error {
	if mounts[path] {
		return fmt.Errorf("mounted entry at %s", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := validateType(path, info, dev); err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := removeEntry(filepath.Join(path, entry.Name()), dev, mounts); err != nil {
				return err
			}
		}
	}
	return os.Remove(path)
}

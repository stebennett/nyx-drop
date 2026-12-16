// Package update coordinates durable, single-writer site replacements. SQLite's
// intent phase selects the winner; filesystem names are never a commit signal.
package update

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"nyx-drop/internal/reaper"
	"nyx-drop/internal/slug"
	"nyx-drop/internal/store"
)

const Marker = ".nyx-generation"

// Coordinator is shared by HTTP serving, PUT, and reaper callbacks. All
// mutations of a particular site run under the caller's shared site mutex.
type Coordinator struct {
	DB                  *store.DB
	Logger              *slog.Logger
	dir, sites, updates string
	mu                  sync.Mutex
	fences              map[string]*atomic.Uint64
	blocked             map[string]bool                             // ambiguous SQL outcome: only a process restart may settle
	Rename              func(string, string) error                  // fault injection; defaults to RENAME_NOREPLACE
	Sync                func(string) error                          // fault injection; defaults to fsync
	RetireCommitted     func(context.Context, string, string) error // fault injection; defaults to DB retirement
}

func New(db *store.DB, dataDir string) (*Coordinator, error) {
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	c := &Coordinator{DB: db, dir: root, sites: filepath.Join(root, "sites"), updates: filepath.Join(root, "updates"), fences: make(map[string]*atomic.Uint64), blocked: make(map[string]bool), Rename: renameNoReplace, Sync: syncPath, RetireCommitted: db.RetireUpdate}
	base, err := os.Lstat(root)
	if err != nil || !base.IsDir() {
		return nil, fmt.Errorf("unsafe data root: %v", err)
	}
	for _, path := range []string{c.sites, filepath.Join(root, "tmp"), c.updates} {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if err := sameDir(root, path); err != nil {
			return nil, err
		}
	}
	if err := privateDir(c.updates); err != nil {
		return nil, err
	}
	if err := c.Sync(root); err != nil {
		return nil, err
	}
	return c, nil
}

// Stamp samples the public lookup fence without taking a site mutation lock.
// An odd value is fenced. A reader must check Current again after opening a
// pinned root and file, before sending headers or bytes.
func (c *Coordinator) Stamp(id string) uint64 {
	c.mu.Lock()
	f := c.fences[id]
	c.mu.Unlock()
	if f == nil {
		return 0 // unknown public hosts never allocate permanent fence entries
	}
	return f.Load()
}
func (c *Coordinator) Current(id string, stamp uint64) bool {
	return stamp&1 == 0 && c.Stamp(id) == stamp
}
func (c *Coordinator) fence(id string) *atomic.Uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.fences[id]
	if f == nil {
		f = &atomic.Uint64{}
		c.fences[id] = f
	}
	return f
}
func (c *Coordinator) isBlocked(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocked[id]
}
func (c *Coordinator) block(id string) { c.mu.Lock(); defer c.mu.Unlock(); c.blocked[id] = true }
func (c *Coordinator) begin(id string) { c.fence(id).Add(1) }
func (c *Coordinator) end(id string)   { c.fence(id).Add(1) }

func (c *Coordinator) live(id string) string     { return filepath.Join(c.sites, id) }
func (c *Coordinator) work(id, op string) string { return filepath.Join(c.updates, id, op) }

// VerifyRoot checks the app-owned marker through the already-pinned tree root.
// An untagged row requires an absent marker, not a malformed marker.
func VerifyRoot(root *os.Root, generation string) error {
	if generation != "" && !store.ValidUpdateOperationID(generation) {
		return errors.New("invalid stored generation")
	}
	info, err := root.Lstat(Marker)
	if generation == "" {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("unexpected generation marker: %v", err)
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != 32 {
		return fmt.Errorf("invalid generation marker: %v", err)
	}
	markerStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || markerStat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return errors.New("marker is not private and app-owned")
	}
	f, err := root.Open(Marker)
	if err != nil {
		return err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return errors.New("changed marker")
	}
	b := make([]byte, 32)
	if _, err := f.ReadAt(b, 0); err != nil {
		return err
	}
	if string(b) != generation {
		return errors.New("generation mismatch")
	}
	return nil
}

func (c *Coordinator) checkTree(path, generation string) error {
	if err := sameDir(c.dir, path); err != nil {
		return err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return VerifyRoot(root, generation)
}

func (c *Coordinator) validStage(tree string) error {
	rel, err := filepath.Rel(filepath.Join(c.dir, "tmp"), tree)
	if err != nil {
		return err
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	if (len(parts) != 2 && len(parts) != 3) || !strings.HasPrefix(parts[0], "upload-") || parts[0] == "upload-" || parts[1] != "tree" {
		return errors.New("update source is not private upload staging")
	}
	if len(parts) == 3 && (parts[2] == "." || parts[2] == ".." || parts[2] == "") {
		return errors.New("invalid staged tree")
	}
	return sameDir(c.dir, tree)
}

// Replace installs an already validated, private extracted tree. The caller
// holds the site's mutation lock; a non-nil result never implies a commit.
func (c *Coordinator) Replace(ctx context.Context, id, tree string, size int64, files int, nowFn func() time.Time, ttl time.Duration) (store.Site, error) {
	if !slug.Valid(id) {
		return store.Site{}, store.ErrNotFound
	}
	if err := c.validStage(tree); err != nil {
		return store.Site{}, err
	}
	if err := c.Settle(ctx, id); err != nil {
		return store.Site{}, err
	}
	row, err := c.DB.Get(ctx, id)
	if err != nil {
		return store.Site{}, err
	}
	now := nowFn().UTC()
	if !row.Permanent && !now.Before(row.ExpiresAt) {
		return store.Site{}, store.ErrNotFound
	}
	if err := c.checkTree(c.live(id), row.ContentGeneration); err != nil {
		return store.Site{}, err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return store.Site{}, err
	}
	op := hex.EncodeToString(raw)
	siteWork := filepath.Join(c.updates, id)
	work := c.work(id, op)
	if err := os.Mkdir(siteWork, 0700); err != nil {
		return store.Site{}, err
	}
	if err := sameDir(c.dir, siteWork); err != nil {
		return store.Site{}, err
	}
	if err := privateDir(siteWork); err != nil {
		return store.Site{}, err
	}
	if err := c.Sync(c.updates); err != nil {
		return store.Site{}, err
	}
	if err := os.Mkdir(work, 0700); err != nil {
		return store.Site{}, err
	}
	if err := sameDir(c.dir, work); err != nil {
		return store.Site{}, err
	}
	if err := privateDir(work); err != nil {
		return store.Site{}, err
	}
	if err := c.Sync(siteWork); err != nil {
		return store.Site{}, err
	}
	next, backup := filepath.Join(work, "new"), filepath.Join(work, "old")
	if err := c.move(tree, next); err != nil {
		return store.Site{}, err
	}
	// No intent yet: next is abandoned staging, never an authority for live.
	if err := os.WriteFile(filepath.Join(next, Marker), []byte(op), 0600); err != nil {
		return store.Site{}, err
	}
	if err := c.syncTree(next); err != nil {
		return store.Site{}, err
	}
	if err := c.syncTree(c.live(id)); err != nil {
		return store.Site{}, err
	}
	if err := c.Sync(c.sites); err != nil {
		return store.Site{}, err
	}
	if err := c.DB.PrepareUpdate(ctx, id, op, row.ContentGeneration); err != nil {
		if errors.Is(err, store.ErrUpdateOutcomeUnknown) {
			c.begin(id)
			c.block(id)
		}
		return store.Site{}, err
	}
	c.begin(id)
	rollback := func(cause error) (store.Site, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := c.settle(cleanup, store.UpdateIntent{SiteID: id, OperationID: op, ExpectedGeneration: row.ContentGeneration, Phase: store.UpdatePrepared}); err != nil {
			c.block(id)
			return store.Site{}, errors.Join(cause, err)
		}
		c.end(id)
		return store.Site{}, cause
	}
	if err := c.move(c.live(id), backup); err != nil {
		return rollback(err)
	}
	if err := c.move(next, c.live(id)); err != nil {
		return rollback(err)
	}
	now = nowFn().UTC()
	if err := c.DB.CommitUpdate(ctx, id, op, row.ContentGeneration, now, now.Add(ttl), size, files); err != nil {
		if errors.Is(err, store.ErrUpdateOutcomeUnknown) {
			c.block(id)
			return store.Site{}, err
		}
		return rollback(err)
	}
	row.UpdatedAt = now
	row.ExpiresAt = now.Add(ttl)
	row.SizeBytes = size
	row.FileCount = files
	row.ContentGeneration = op
	c.end(id) // winner and metadata are durable; cleanup is not part of PUT success
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := c.Settle(cleanup, id); err != nil {
		if errors.Is(err, store.ErrUpdateOutcomeUnknown) {
			c.block(id)
		}
		if c.Logger != nil {
			c.Logger.Error("deferred update cleanup", "site", id, "operation", op, "phase", store.UpdateCommitted, "error", err)
		}
		// A known committed winner remains servable when cleanup is deferred.
	}
	return row, nil
}

// Settle is called under the shared site lock before PUT or reaping. An
// ambiguous same-process decision cannot be resolved from readable SQLite.
func (c *Coordinator) Settle(ctx context.Context, id string) error {
	if !slug.Valid(id) {
		return store.ErrInvalidUpdateID
	}
	if c.isBlocked(id) {
		return store.ErrUpdateOutcomeUnknown
	}
	intent, err := c.DB.GetUpdateIntent(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		if errors.Is(err, store.ErrUpdateOutcomeUnknown) {
			c.block(id)
		}
		return err
	}
	if intent.Phase != store.UpdateCommitted {
		return errors.New("prepared update requires restart")
	}
	if err := c.settle(ctx, intent); err != nil {
		if errors.Is(err, store.ErrUpdateOutcomeUnknown) {
			c.block(id)
		}
		return err
	}
	return nil
}

// Recover must run after store.Open's FULL checkpoint and before generic
// sweeps/readiness. It is idempotent, and fails closed on unknown debris.
func (c *Coordinator) Recover(ctx context.Context) error {
	if err := sameDir(c.dir, c.updates); err != nil {
		return err
	}
	intents, err := c.DB.ListUpdateIntents(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]store.UpdateIntent, len(intents))
	for _, i := range intents {
		byID[i.SiteID] = i
	}
	entries, err := os.ReadDir(c.updates)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id := entry.Name()
		if !slug.Valid(id) || !entry.IsDir() {
			return fmt.Errorf("invalid private site entry %q", id)
		}
		siteWork := filepath.Join(c.updates, id)
		if err := sameDir(c.dir, siteWork); err != nil {
			return err
		}
		if err := privateDir(siteWork); err != nil {
			return err
		}
		ops, err := os.ReadDir(siteWork)
		if err != nil {
			return err
		}
		intent, tracked := byID[id]
		for _, op := range ops {
			if !store.ValidUpdateOperationID(op.Name()) || !op.IsDir() {
				return fmt.Errorf("invalid private operation %q", op.Name())
			}
			path := c.work(id, op.Name())
			if err := sameDir(c.dir, path); err != nil {
				return err
			}
			if err := privateDir(path); err != nil {
				return err
			}
			if tracked && op.Name() == intent.OperationID {
				continue
			}
			children, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			for _, child := range children {
				if child.Name() != "new" || !child.IsDir() {
					return fmt.Errorf("unreferenced backup or unknown update entry %s", path)
				}
			}
			if err := reaper.SafeRemoveTree(path); err != nil {
				return err
			}
			if err := c.Sync(siteWork); err != nil {
				return err
			}
		}
		if !tracked {
			if err := os.Remove(siteWork); err != nil {
				return err
			}
			if err := c.Sync(c.updates); err != nil {
				return err
			}
		}
	}
	for _, intent := range intents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.settle(ctx, intent); err != nil {
			return fmt.Errorf("recover site %s operation %s phase %s: %w", intent.SiteID, intent.OperationID, intent.Phase, err)
		}
	}
	return nil
}

func (c *Coordinator) settle(ctx context.Context, i store.UpdateIntent) error {
	id, op := i.SiteID, i.OperationID
	if !slug.Valid(id) || !store.ValidUpdateOperationID(op) {
		return store.ErrInvalidUpdateID
	}
	row, err := c.DB.Get(ctx, id)
	if err != nil {
		return err
	}
	expected := i.ExpectedGeneration
	if i.Phase == store.UpdateCommitted {
		expected = op
	}
	if row.ContentGeneration != expected {
		return errors.New("intent phase and row generation disagree")
	}
	work := c.work(id, op)
	if err := sameDir(c.dir, work); err != nil {
		return err
	}
	children, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	for _, child := range children {
		if child.Name() != "new" && child.Name() != "old" || !child.IsDir() {
			return fmt.Errorf("unexpected operation entry %q", child.Name())
		}
	}
	live, next, backup := c.live(id), filepath.Join(work, "new"), filepath.Join(work, "old")
	l, err := realDirIfExists(c.dir, live)
	if err != nil {
		return err
	}
	n, err := realDirIfExists(c.dir, next)
	if err != nil {
		return err
	}
	b, err := realDirIfExists(c.dir, backup)
	if err != nil {
		return err
	}
	switch i.Phase {
	case store.UpdatePrepared:
		switch {
		case l && !b:
			if err := c.checkTree(live, i.ExpectedGeneration); err != nil {
				return err
			}
			// next is losing debris; it may be partially removed during a prior attempt.
		case !l && b && n:
			if err := c.checkTree(backup, i.ExpectedGeneration); err != nil {
				return err
			}
			if err := c.move(backup, live); err != nil {
				return err
			}
		case l && b && !n:
			if err := c.checkTree(live, op); err != nil {
				return err
			}
			if err := c.checkTree(backup, i.ExpectedGeneration); err != nil {
				return err
			}
			if err := c.move(live, next); err != nil {
				return err
			}
			if err := c.move(backup, live); err != nil {
				return err
			}
		default:
			return errors.New("unrecognized prepared tree layout")
		}
		if err := c.syncWinner(live, work); err != nil {
			return err
		}
		if n || l && b {
			if err := reaper.SafeRemoveTree(next); err != nil {
				return err
			}
			if err := c.Sync(work); err != nil {
				return err
			}
		}
		if err := c.DB.RetirePreparedUpdate(ctx, id, op, i.ExpectedGeneration); err != nil {
			return err
		}
	case store.UpdateCommitted:
		if !l || n {
			return errors.New("missing committed tree or unexpected staging")
		}
		if err := c.checkTree(live, op); err != nil {
			return err
		}
		if err := c.syncWinner(live, work); err != nil {
			return err
		}
		if b {
			if err := reaper.SafeRemoveTree(backup); err != nil {
				return err
			}
			if err := c.Sync(work); err != nil {
				return err
			}
		}
		if err := c.RetireCommitted(ctx, id, op); err != nil {
			return err
		}
	default:
		return errors.New("unrecognized intent phase")
	}
	if err := os.Remove(work); err != nil {
		return err
	}
	if err := c.Sync(filepath.Join(c.updates, id)); err != nil {
		return err
	}
	// Retired operations must not leave an empty site namespace indefinitely.
	if err := os.Remove(filepath.Join(c.updates, id)); err != nil && !errors.Is(err, syscall.ENOTEMPTY) {
		return err
	}
	return c.Sync(c.updates)
}
func (c *Coordinator) syncWinner(live, work string) error {
	if err := c.syncTree(live); err != nil {
		return err
	}
	for _, p := range []string{c.sites, work, filepath.Dir(work)} {
		if err := c.Sync(p); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) move(src, dst string) error {
	if err := sameDir(c.dir, filepath.Dir(src)); err != nil {
		return err
	}
	if err := sameDir(c.dir, filepath.Dir(dst)); err != nil {
		return err
	}
	if err := sameDir(c.dir, src); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := c.Rename(src, dst); err != nil {
		return err
	}
	// Both parents must be durable before advancing to the next protocol step.
	if err := c.Sync(filepath.Dir(src)); err != nil {
		return err
	}
	if filepath.Dir(dst) != filepath.Dir(src) {
		if err := c.Sync(filepath.Dir(dst)); err != nil {
			return err
		}
	}
	return nil
}

func privateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || !ok || stat.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("update directory is not private and app-owned: %s", path)
	}
	return nil
}

func sameDir(root, path string) error {
	a, err := os.Lstat(root)
	if err != nil {
		return err
	}
	b, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !a.IsDir() || !b.IsDir() {
		return fmt.Errorf("not a real directory: %s", path)
	}
	aa, ok := a.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("unsupported filesystem stat")
	}
	bb, ok := b.Sys().(*syscall.Stat_t)
	if !ok || bb.Dev != aa.Dev {
		return fmt.Errorf("cross-filesystem directory: %s", path)
	}
	mounts, err := reaper.MountedPaths()
	if err != nil {
		return err
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || len(rel) >= 3 && rel[:3] == "../" {
		return errors.New("path outside data root")
	}
	for p := root; p != path; {
		part := rel
		if at := indexSlash(rel); at >= 0 {
			part = rel[:at]
		}
		if part == "." {
			break
		}
		p = filepath.Join(p, part)
		mountRel, _ := filepath.Rel(root, p)
		if mounts[filepath.Join(canonical, mountRel)] && p != root {
			return fmt.Errorf("mounted component: %s", p)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Dev != aa.Dev {
			return fmt.Errorf("unsafe component: %s", p)
		}
		rel, err = filepath.Rel(p, path)
		if err != nil {
			return err
		}
	}
	return nil
}
func indexSlash(s string) int {
	for i := range s {
		if s[i] == os.PathSeparator {
			return i
		}
	}
	return -1
}
func realDirIfExists(root, path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, sameDir(root, path)
}
func (c *Coordinator) syncTree(path string) error {
	if err := sameDir(c.dir, path); err != nil {
		return err
	}
	var dirs []string
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsafe tree entry: %s", p)
		}
		if info.IsDir() {
			if err := sameDir(c.dir, p); err != nil {
				return err
			}
			dirs = append(dirs, p)
			return nil
		}
		if info.Sys().(*syscall.Stat_t).Dev != device(c.dir) {
			return fmt.Errorf("cross-filesystem file: %s", p)
		}
		return c.Sync(p)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := c.Sync(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}
func device(path string) uint64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return info.Sys().(*syscall.Stat_t).Dev
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Linux RENAME_NOREPLACE avoids replacing a destination even if another
// writer outside the single-writer contract races the preflight check.
func renameNoReplace(src, dst string) error {
	a, err := syscall.BytePtrFromString(src)
	if err != nil {
		return err
	}
	b, err := syscall.BytePtrFromString(dst)
	if err != nil {
		return err
	}
	atFDCWD := uintptr(^uint(99))
	if renameat2Syscall == 0 {
		return errors.New("renameat2 unsupported on this architecture")
	}
	_, _, errno := syscall.RawSyscall6(renameat2Syscall, atFDCWD, uintptr(unsafe.Pointer(a)), atFDCWD, uintptr(unsafe.Pointer(b)), 1, 0)
	if errno != 0 {
		return &os.LinkError{Op: "renameat2", Old: src, New: dst, Err: errno}
	}
	return nil
}

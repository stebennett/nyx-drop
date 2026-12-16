package reaper

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestVolumeLockExclusive(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireVolume(dir); err == nil {
		t.Fatal("second writer acquired volume lock")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	second, err := AcquireVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := second(); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeLockRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".nyx-volume.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireVolume(dir); err == nil {
		t.Fatal("symlink accepted")
	}
	b, err := os.ReadFile(outside)
	if err != nil || string(b) != "keep" {
		t.Fatalf("target changed: %q %v", b, err)
	}
}

func TestStartupRejectsSeparateSiteStorageMount(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"sites", "tmp", "updates"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := validateStorage(dir, nil); err != nil {
		t.Fatalf("same filesystem rejected: %v", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(cwd, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateStorage(rel, map[string]bool{filepath.Join(dir, "tmp"): true}); err == nil {
		t.Fatal("relative DATA_DIR bypassed mount detection")
	}
	for _, name := range []string{"sites", "tmp", "updates", "sites/child", "updates/child"} {
		mounts := map[string]bool{filepath.Join(dir, name): true}
		if err := validateStorage(dir, mounts); err == nil {
			t.Fatalf("accepted mount %s", name)
		}
	}
}

func TestMountInfoDecoding(t *testing.T) {
	mounts, err := parseMountInfo([]byte("77 42 8:1 / /data/sites/old\\040site rw - ext4 /dev/sda rw\n78 42 8:1 / /data/tmp/sub rw - ext4 /dev/sda rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !mounts["/data/sites/old site"] || !mounts["/data/tmp/sub"] {
		t.Fatalf("mounts=%v", mounts)
	}
	if _, err := parseMountInfo([]byte("invalid")); err == nil {
		t.Fatal("malformed mount table accepted")
	}
}

func TestCleanupRefusesMountedSubtree(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "stale")
	child := filepath.Join(tree, "mounted")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(tree)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	dev := parent.Sys().(*syscall.Stat_t).Dev
	if err := validateEntry(tree, info, dev, map[string]bool{child: true}); err == nil || !strings.Contains(err.Error(), "mounted entry") {
		t.Fatalf("mount check: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tree, "keep")); err != nil {
		t.Fatal(err)
	}
}

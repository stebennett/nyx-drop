package reaper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// AcquireVolume prevents overlapping processes from mutating or reconciling
// the same volume. The lock file is outside both cleanup namespaces. Acquire
// before opening SQLite and release only after the server and DB are stopped.
func AcquireVolume(dataDir string) (func() error, error) {
	parent, err := os.Lstat(dataDir)
	if err != nil {
		return nil, err
	}
	if !parent.IsDir() {
		return nil, errors.New("data directory is not a real directory")
	}
	path := filepath.Join(dataDir, ".nyx-volume.lock")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, fmt.Errorf("open volume lock: %w", err)
	}
	fail := func(err error) (func() error, error) {
		file.Close()
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return fail(err)
	}
	current, err := os.Lstat(path)
	if err != nil {
		return fail(err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, current) {
		return fail(errors.New("volume lock is not a regular file"))
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(fmt.Errorf("exclusive volume lock unavailable: %w", err))
	}
	return func() error {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		return errors.Join(err, file.Close())
	}, nil
}

// MountedPaths reports all Linux mountpoints, including same-device bind mounts.
func MountedPaths() (map[string]bool, error) { return mountedPaths() }

// mountedPaths includes bind mounts whose device number matches their parent.
// Refuse cleanup when the Linux mount table cannot be read or parsed.
func mountedPaths() (map[string]bool, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMountInfo(data)
}

func parseMountInfo(data []byte) (map[string]bool, error) {
	mounts := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			return nil, errors.New("invalid mountinfo line")
		}
		point := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(fields[4])
		if !filepath.IsAbs(point) {
			return nil, errors.New("invalid mount path")
		}
		mounts[filepath.Clean(point)] = true
	}
	return mounts, nil
}

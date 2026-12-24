//go:build linux

package shm

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const defaultPreallocate = true

func defaultFinder(name string) string {
	if dir := os.Getenv(envShmDir); dir != "" {
		return filepath.Join(dir, name)
	}
	const devShm = "/dev/shm"
	if info, err := os.Stat(devShm); err == nil && info.IsDir() {
		if unix.Access(devShm, unix.W_OK|unix.X_OK) == nil {
			return filepath.Join(devShm, name)
		}
	}
	return filepath.Join(os.TempDir(), name)
}

func preallocateFile(fd int, size int64) error {
	for {
		err := unix.Fallocate(fd, 0, 0, size)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil {
			return nil
		}
		// Gracefully fall back on filesystems that do not support fallocate.
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
			return nil
		}
		return err
	}
}

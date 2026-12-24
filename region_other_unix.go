//go:build unix && !linux

package shm

import (
	"os"
	"path/filepath"
)

const defaultPreallocate = false

func defaultFinder(name string) string {
	if dir := os.Getenv(envShmDir); dir != "" {
		return filepath.Join(dir, name)
	}
	return filepath.Join(os.TempDir(), name)
}

func preallocateFile(_ int, _ int64) error {
	return nil
}

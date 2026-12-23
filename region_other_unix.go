//go:build unix && !linux

package shm

import (
	"os"
	"path/filepath"
)

const defaultPreallocate = false

func defaultFinder(name string) string {
	return filepath.Join(os.TempDir(), name)
}

func preallocateFile(_ int, _ int64) error {
	return nil
}

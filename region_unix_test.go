//go:build unix

package shm

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestPOSIXInodeLockTableIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "posix-lock-test")

	e1, created1, err := acquireInodeEntry(path, unix.O_CREAT|unix.O_RDWR, 0o600, false, false, false, false)
	require.NoError(t, err)
	require.True(t, created1)

	e2, created2, err := acquireInodeEntry(path, unix.O_RDWR, 0o600, false, false, false, false)
	require.NoError(t, err)
	require.False(t, created2)
	require.Same(t, e1, e2)

	lk1 := newPosixFileLock(e1, false, true)
	lk2 := newPosixFileLock(e2, false, true)

	ok, err := lk1.tryLockWorker(1)
	require.NoError(t, err)
	require.True(t, ok)

	// Second handle in the same process must NOT steal slot 1.
	ok, err = lk2.tryLockWorker(1)
	require.NoError(t, err)
	require.False(t, ok)

	ok, err = lk2.tryLockWorker(2)
	require.NoError(t, err)
	require.True(t, ok)

	// Closing handle 2 must keep handle 1's lock alive and keep the shared fd open.
	require.NoError(t, lk2.close())
	alive, err := lk1.isWorkerAlive(1)
	require.NoError(t, err)
	require.True(t, alive)
	alive2, err := lk1.isWorkerAlive(2)
	require.NoError(t, err)
	require.False(t, alive2)

	// Slot 2 is now reusable.
	e3, _, err := acquireInodeEntry(path, unix.O_RDWR, 0o600, false, false, false, false)
	require.NoError(t, err)
	lk3 := newPosixFileLock(e3, false, true)
	ok, err = lk3.tryLockWorker(2)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, lk3.close())
	require.NoError(t, lk1.close())
}

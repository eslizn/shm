package shm

import "fmt"

const (
	// lockBaseOffset places all kernel byte-range locks far beyond EOF.
	// Both POSIX fcntl and Windows LockFileEx permit locking offsets beyond EOF.
	// Because Windows LockFileEx is mandatory for ReadFile/WriteFile, keeping locks
	// away from [0..EOF] ensures Attach* header reads never hit ERROR_LOCK_VIOLATION.
	lockBaseOffset int64 = int64(1) << 50

	lockOffsetInit   int64 = lockBaseOffset + 0
	lockOffsetGlobal int64 = lockBaseOffset + 1
)

func lockOffsetWorker(slot int) int64 {
	return lockBaseOffset + 1 + int64(slot)
}

type fileLock interface {
	lockInit(exclusive bool) error
	unlockInit() error

	tryLockGlobalExclusive() (bool, error)
	lockGlobalShared() error
	unlockGlobal() error

	tryLockWorker(slot int) (bool, error)
	unlockWorker(slot int) error
	isWorkerAlive(slot int) (bool, error)

	close() error
}

// envShmDir overrides the base directory used by the default Finder on every platform.
const envShmDir = "SHM_DIR"

// ensureExclusiveAccess verifies that no other live handle (in this or any other process)
// currently maps the file, by briefly taking the global lock exclusively. It must be called
// while holding the init lock and before this handle takes the global lock shared.
func ensureExclusiveAccess(lk fileLock) error {
	alone, err := lk.tryLockGlobalExclusive()
	if err != nil {
		return err
	}
	if !alone {
		return fmt.Errorf("%w: refusing to rebuild a mapping attached by another live handle", ErrBusy)
	}
	return lk.unlockGlobal()
}

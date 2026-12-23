package shm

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

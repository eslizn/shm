//go:build unix && !linux

package shm

func useOFDLocks() bool {
	return false
}

func disableOFDLocks() {}

func newPlatformFileLock(_ int, _ string, readOnly bool, fallbackEntry *posixInodeEntry) fileLock {
	return newPosixFileLock(fallbackEntry, readOnly, true)
}

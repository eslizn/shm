//go:build windows

package shm

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

type winFileLock struct {
	fp              windows.Handle
	readOnly        bool
	initLocked      bool
	globalHeld      bool
	globalExclusive bool
	workerSlot      int
}

func newWinFileLock(fp windows.Handle, readOnly bool) *winFileLock {
	return &winFileLock{
		fp:       fp,
		readOnly: readOnly,
	}
}

func makeOverlapped(off int64) *windows.Overlapped {
	u := uint64(off)
	return &windows.Overlapped{
		Offset:     uint32(u),
		OffsetHigh: uint32(u >> 32),
	}
}

func (l *winFileLock) lockInit(exclusive bool) error {
	var flags uint32
	if exclusive {
		flags = windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if err := windows.LockFileEx(l.fp, flags, 0, 1, 0, makeOverlapped(lockOffsetInit)); err != nil {
		return fmt.Errorf("%w: LockFileEx init: %w", ErrSystemCall, err)
	}
	l.initLocked = true
	return nil
}

func (l *winFileLock) unlockInit() error {
	if !l.initLocked {
		return nil
	}
	err := windows.UnlockFileEx(l.fp, 0, 1, 0, makeOverlapped(lockOffsetInit))
	l.initLocked = false
	if err != nil {
		return fmt.Errorf("%w: UnlockFileEx init: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *winFileLock) tryLockGlobalExclusive() (bool, error) {
	if l.readOnly {
		return false, nil
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(l.fp, flags, 0, 1, 0, makeOverlapped(lockOffsetGlobal))
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, fmt.Errorf("%w: LockFileEx global exclusive: %w", ErrSystemCall, err)
	}
	l.globalHeld = true
	l.globalExclusive = true
	return true, nil
}

func (l *winFileLock) lockGlobalShared() error {
	if l.globalHeld && !l.globalExclusive {
		return nil
	}
	// Windows does not support atomic exclusive-to-shared lock downgrade.
	// Safe while Byte 0 init exclusive lock is held.
	if l.globalExclusive {
		if err := windows.UnlockFileEx(l.fp, 0, 1, 0, makeOverlapped(lockOffsetGlobal)); err != nil {
			return fmt.Errorf("%w: UnlockFileEx global downgrade: %w", ErrSystemCall, err)
		}
		l.globalHeld = false
		l.globalExclusive = false
	}
	if err := windows.LockFileEx(l.fp, 0, 0, 1, 0, makeOverlapped(lockOffsetGlobal)); err != nil {
		return fmt.Errorf("%w: LockFileEx global shared: %w", ErrSystemCall, err)
	}
	l.globalHeld = true
	l.globalExclusive = false
	return nil
}

func (l *winFileLock) unlockGlobal() error {
	if !l.globalHeld {
		return nil
	}
	err := windows.UnlockFileEx(l.fp, 0, 1, 0, makeOverlapped(lockOffsetGlobal))
	l.globalHeld = false
	l.globalExclusive = false
	if err != nil {
		return fmt.Errorf("%w: UnlockFileEx global: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *winFileLock) tryLockWorker(slot int) (bool, error) {
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(l.fp, flags, 0, 1, 0, makeOverlapped(lockOffsetWorker(slot)))
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, fmt.Errorf("%w: LockFileEx worker: %w", ErrSystemCall, err)
	}
	l.workerSlot = slot
	return true, nil
}

func (l *winFileLock) unlockWorker(slot int) error {
	if slot <= 0 {
		return nil
	}
	err := windows.UnlockFileEx(l.fp, 0, 1, 0, makeOverlapped(lockOffsetWorker(slot)))
	if l.workerSlot == slot {
		l.workerSlot = 0
	}
	if err != nil {
		return fmt.Errorf("%w: UnlockFileEx worker: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *winFileLock) isWorkerAlive(slot int) (bool, error) {
	if slot == l.workerSlot && slot > 0 {
		return true, nil
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	ov := makeOverlapped(lockOffsetWorker(slot))
	err := windows.LockFileEx(l.fp, flags, 0, 1, 0, ov)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return true, nil
		}
		return false, fmt.Errorf("%w: LockFileEx probe worker: %w", ErrSystemCall, err)
	}
	_ = windows.UnlockFileEx(l.fp, 0, 1, 0, ov)
	return false, nil
}

func (l *winFileLock) close() error {
	var errs []error
	if l.workerSlot > 0 {
		if err := l.unlockWorker(l.workerSlot); err != nil {
			errs = append(errs, err)
		}
	}
	if l.globalHeld {
		if err := l.unlockGlobal(); err != nil {
			errs = append(errs, err)
		}
	}
	if l.initLocked {
		if err := l.unlockInit(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

//go:build linux

package shm

import (
	"errors"
	"fmt"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// ofdDisabled flips to true if the kernel/seccomp rejects F_OFD_SETLK with EINVAL.
var ofdDisabled atomic.Bool

type linuxOFDLock struct {
	fd              int
	readOnly        bool
	initLocked      bool
	globalHeld      bool
	globalExclusive bool
	workerSlot      int
}

func newPlatformFileLock(fd int, path string, readOnly bool, fallbackEntry *posixInodeEntry) fileLock {
	_ = path
	if fallbackEntry != nil {
		return newPosixFileLock(fallbackEntry, readOnly, true)
	}
	return &linuxOFDLock{
		fd:       fd,
		readOnly: readOnly,
	}
}

func useOFDLocks() bool {
	return !ofdDisabled.Load()
}

func disableOFDLocks() {
	ofdDisabled.Store(true)
}

func (l *linuxOFDLock) lockInit(exclusive bool) error {
	lockType := int16(unix.F_RDLCK)
	if exclusive {
		lockType = unix.F_WRLCK
	}
	lk := unix.Flock_t{
		Type:   lockType,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetInit,
		Len:    1,
		Pid:    0, // Required by Linux OFD locks.
	}
	if err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLKW, &lk); err != nil {
		return err
	}
	l.initLocked = true
	return nil
}

func (l *linuxOFDLock) unlockInit() error {
	if !l.initLocked {
		return nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_UNLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetInit,
		Len:    1,
		Pid:    0,
	}
	err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLK, &lk)
	l.initLocked = false
	if err != nil {
		return fmt.Errorf("%w: ofd unlockInit: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *linuxOFDLock) tryLockGlobalExclusive() (bool, error) {
	if l.readOnly {
		return false, nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_WRLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetGlobal,
		Len:    1,
		Pid:    0,
	}
	err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLK, &lk)
	if err != nil {
		if isLockContention(err) {
			return false, nil
		}
		return false, fmt.Errorf("%w: ofd tryLockGlobalExclusive: %w", ErrSystemCall, err)
	}
	l.globalHeld = true
	l.globalExclusive = true
	return true, nil
}

func (l *linuxOFDLock) lockGlobalShared() error {
	lk := unix.Flock_t{
		Type:   unix.F_RDLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetGlobal,
		Len:    1,
		Pid:    0,
	}
	if err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLKW, &lk); err != nil {
		return fmt.Errorf("%w: ofd lockGlobalShared: %w", ErrSystemCall, err)
	}
	l.globalHeld = true
	l.globalExclusive = false
	return nil
}

func (l *linuxOFDLock) unlockGlobal() error {
	if !l.globalHeld {
		return nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_UNLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetGlobal,
		Len:    1,
		Pid:    0,
	}
	err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLK, &lk)
	l.globalHeld = false
	l.globalExclusive = false
	if err != nil {
		return fmt.Errorf("%w: ofd unlockGlobal: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *linuxOFDLock) tryLockWorker(slot int) (bool, error) {
	lk := unix.Flock_t{
		Type:   unix.F_WRLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetWorker(slot),
		Len:    1,
		Pid:    0,
	}
	err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLK, &lk)
	if err != nil {
		if isLockContention(err) {
			return false, nil
		}
		return false, fmt.Errorf("%w: ofd tryLockWorker: %w", ErrSystemCall, err)
	}
	l.workerSlot = slot
	return true, nil
}

func (l *linuxOFDLock) unlockWorker(slot int) error {
	if slot <= 0 {
		return nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_UNLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetWorker(slot),
		Len:    1,
		Pid:    0,
	}
	err := fcntlFlockRetry(l.fd, unix.F_OFD_SETLK, &lk)
	if l.workerSlot == slot {
		l.workerSlot = 0
	}
	if err != nil {
		return fmt.Errorf("%w: ofd unlockWorker: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *linuxOFDLock) isWorkerAlive(slot int) (bool, error) {
	if slot == l.workerSlot && slot > 0 {
		return true, nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_WRLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetWorker(slot),
		Len:    1,
		Pid:    0,
	}
	if err := fcntlFlockRetry(l.fd, unix.F_OFD_GETLK, &lk); err != nil {
		return false, fmt.Errorf("%w: ofd isWorkerAlive: %w", ErrSystemCall, err)
	}
	return lk.Type != unix.F_UNLCK, nil
}

func (l *linuxOFDLock) close() error {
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

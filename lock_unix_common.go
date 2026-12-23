//go:build unix

package shm

import (
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sys/unix"
)

type inodeKey struct {
	dev uint64
	ino uint64
}

type posixInodeEntry struct {
	key               inodeKey
	fd                int
	writable          bool
	retiredFDs        []int
	refs              int
	initMu            sync.RWMutex
	mu                sync.Mutex
	globalSharedCount int
	globalExclusive   bool
	localWorkers      map[int]struct{}
}

var (
	inodeTableMu sync.Mutex
	inodeTable   = make(map[inodeKey]*posixInodeEntry)
)

func fcntlFlockRetry(fd int, cmd int, lk *unix.Flock_t) error {
	for {
		err := unix.FcntlFlock(uintptr(fd), cmd, lk)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func isLockContention(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN)
}

func acquireInodeEntry(path string, openFlags int, perm uint32, permSet bool, createOnly bool, openOnly bool, readOnly bool) (*posixInodeEntry, bool, error) {
	inodeTableMu.Lock()
	defer inodeTableMu.Unlock()

	var st unix.Stat_t
	statErr := unix.Stat(path, &st)
	if statErr == nil {
		if createOnly {
			return nil, false, fmt.Errorf("%w: %s", ErrAlreadyExists, path)
		}
		key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
		if entry, ok := inodeTable[key]; ok {
			if !readOnly && !entry.writable {
				// Upgrade shared fd to O_RDWR without closing the previous fd so POSIX locks remain intact.
				fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, perm)
				if err != nil {
					return nil, false, wrapUnixOpenErr(err, path)
				}
				var st2 unix.Stat_t
				if err := unix.Fstat(fd, &st2); err != nil {
					_ = unix.Close(fd)
					return nil, false, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
				}
				if uint64(st2.Dev) != key.dev || uint64(st2.Ino) != key.ino {
					// File was replaced concurrently between stat and open; register under its real inode key.
					newKey := inodeKey{dev: uint64(st2.Dev), ino: uint64(st2.Ino)}
					if existing, ok := inodeTable[newKey]; ok {
						existing.retiredFDs = append(existing.retiredFDs, fd)
						if !existing.writable {
							existing.retiredFDs[len(existing.retiredFDs)-1] = existing.fd
							existing.fd = fd
							existing.writable = true
						}
						existing.refs++
						return existing, false, nil
					}
					newEntry := &posixInodeEntry{
						key:          newKey,
						fd:           fd,
						writable:     true,
						refs:         1,
						localWorkers: make(map[int]struct{}),
					}
					inodeTable[newKey] = newEntry
					return newEntry, false, nil
				}
				entry.retiredFDs = append(entry.retiredFDs, entry.fd)
				entry.fd = fd
				entry.writable = true
			}
			entry.refs++
			return entry, false, nil
		}
		// File exists on disk, not yet tracked in this process.
		flags := openFlags &^ (unix.O_CREAT | unix.O_EXCL)
		fd, err := unix.Open(path, flags|unix.O_CLOEXEC, perm)
		if err != nil {
			return nil, false, wrapUnixOpenErr(err, path)
		}
		var st2 unix.Stat_t
		if err := unix.Fstat(fd, &st2); err != nil {
			_ = unix.Close(fd)
			return nil, false, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
		}
		newKey := inodeKey{dev: uint64(st2.Dev), ino: uint64(st2.Ino)}
		if existing, ok := inodeTable[newKey]; ok {
			// Same inode appeared in table; retain fd in retiredFDs to avoid dropping POSIX locks.
			existing.retiredFDs = append(existing.retiredFDs, fd)
			if !readOnly && !existing.writable {
				existing.retiredFDs[len(existing.retiredFDs)-1] = existing.fd
				existing.fd = fd
				existing.writable = true
			}
			existing.refs++
			return existing, false, nil
		}
		entry := &posixInodeEntry{
			key:          newKey,
			fd:           fd,
			writable:     !readOnly,
			refs:         1,
			localWorkers: make(map[int]struct{}),
		}
		inodeTable[newKey] = entry
		return entry, false, nil
	}

	if !errors.Is(statErr, unix.ENOENT) {
		return nil, false, wrapUnixOpenErr(statErr, path)
	}
	if openOnly {
		return nil, false, fmt.Errorf("%w: %s", ErrNotFound, path)
	}

	var fd int
	var err error
	created := false
	if permSet && !readOnly && (openFlags&unix.O_CREAT) != 0 {
		fd, err = unix.Open(path, openFlags|unix.O_EXCL|unix.O_CLOEXEC, perm)
		if err == nil {
			created = true
			if err := unix.Fchmod(fd, perm); err != nil {
				_ = unix.Close(fd)
				return nil, false, fmt.Errorf("%w: fchmod: %w", ErrSystemCall, err)
			}
		} else if errors.Is(err, unix.EEXIST) && !createOnly {
			fd, err = unix.Open(path, (openFlags&^(unix.O_CREAT|unix.O_EXCL))|unix.O_CLOEXEC, perm)
			if err != nil {
				return nil, false, wrapUnixOpenErr(err, path)
			}
		} else {
			return nil, false, wrapUnixOpenErr(err, path)
		}
	} else {
		fd, err = unix.Open(path, openFlags|unix.O_CLOEXEC, perm)
		if err != nil {
			return nil, false, wrapUnixOpenErr(err, path)
		}
		created = (openFlags & unix.O_CREAT) != 0
	}
	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil {
		_ = unix.Close(fd)
		return nil, false, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
	}
	key := inodeKey{dev: uint64(st2.Dev), ino: uint64(st2.Ino)}
	if existing, ok := inodeTable[key]; ok {
		existing.retiredFDs = append(existing.retiredFDs, fd)
		if !readOnly && !existing.writable {
			existing.retiredFDs[len(existing.retiredFDs)-1] = existing.fd
			existing.fd = fd
			existing.writable = true
		}
		existing.refs++
		return existing, false, nil
	}
	entry := &posixInodeEntry{
		key:          key,
		fd:           fd,
		writable:     !readOnly,
		refs:         1,
		localWorkers: make(map[int]struct{}),
	}
	inodeTable[key] = entry
	return entry, created, nil
}

func releaseInodeEntry(entry *posixInodeEntry) error {
	if entry == nil {
		return nil
	}
	inodeTableMu.Lock()
	defer inodeTableMu.Unlock()

	entry.refs--
	if entry.refs > 0 {
		return nil
	}
	delete(inodeTable, entry.key)
	var firstErr error
	if err := unix.Close(entry.fd); err != nil && firstErr == nil {
		firstErr = err
	}
	for _, rfd := range entry.retiredFDs {
		if err := unix.Close(rfd); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	entry.retiredFDs = nil
	if firstErr != nil {
		return fmt.Errorf("%w: close: %w", ErrSystemCall, firstErr)
	}
	return nil
}

type posixFileLock struct {
	entry           *posixInodeEntry
	ownsEntry       bool
	readOnly        bool
	initLocked      bool
	initExclusive   bool
	globalHeld      bool
	globalExclusive bool
	workerSlot      int
}

func newPosixFileLock(entry *posixInodeEntry, readOnly bool, ownsEntry bool) *posixFileLock {
	return &posixFileLock{
		entry:     entry,
		readOnly:  readOnly,
		ownsEntry: ownsEntry,
	}
}

func (l *posixFileLock) lockInit(exclusive bool) error {
	if exclusive {
		l.entry.initMu.Lock()
	} else {
		l.entry.initMu.RLock()
	}

	lockType := int16(unix.F_RDLCK)
	if exclusive {
		lockType = unix.F_WRLCK
	}
	lk := unix.Flock_t{
		Type:   lockType,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetInit,
		Len:    1,
	}
	if err := fcntlFlockRetry(l.entry.fd, unix.F_SETLKW, &lk); err != nil {
		if exclusive {
			l.entry.initMu.Unlock()
		} else {
			l.entry.initMu.RUnlock()
		}
		return fmt.Errorf("%w: fcntl lockInit: %w", ErrSystemCall, err)
	}
	l.initLocked = true
	l.initExclusive = exclusive
	return nil
}

func (l *posixFileLock) unlockInit() error {
	if !l.initLocked {
		return nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_UNLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetInit,
		Len:    1,
	}
	err := fcntlFlockRetry(l.entry.fd, unix.F_SETLK, &lk)
	l.initLocked = false
	excl := l.initExclusive
	l.initExclusive = false
	if excl {
		l.entry.initMu.Unlock()
	} else {
		l.entry.initMu.RUnlock()
	}
	if err != nil {
		return fmt.Errorf("%w: fcntl unlockInit: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *posixFileLock) tryLockGlobalExclusive() (bool, error) {
	if l.readOnly {
		return false, nil
	}
	l.entry.mu.Lock()
	defer l.entry.mu.Unlock()

	// If another handle in this process already holds the global lock, not alone.
	if l.entry.globalSharedCount > 0 || l.entry.globalExclusive {
		return false, nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_WRLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetGlobal,
		Len:    1,
	}
	err := fcntlFlockRetry(l.entry.fd, unix.F_SETLK, &lk)
	if err != nil {
		if isLockContention(err) {
			return false, nil
		}
		return false, fmt.Errorf("%w: fcntl tryLockGlobalExclusive: %w", ErrSystemCall, err)
	}
	l.entry.globalExclusive = true
	l.globalHeld = true
	l.globalExclusive = true
	return true, nil
}

func (l *posixFileLock) lockGlobalShared() error {
	l.entry.mu.Lock()
	defer l.entry.mu.Unlock()

	if l.globalHeld && !l.globalExclusive {
		return nil
	}
	if l.entry.globalSharedCount == 0 {
		lk := unix.Flock_t{
			Type:   unix.F_RDLCK,
			Whence: unix.SEEK_SET,
			Start:  lockOffsetGlobal,
			Len:    1,
		}
		if err := fcntlFlockRetry(l.entry.fd, unix.F_SETLKW, &lk); err != nil {
			return fmt.Errorf("%w: fcntl lockGlobalShared: %w", ErrSystemCall, err)
		}
	}
	if l.globalExclusive {
		l.entry.globalExclusive = false
		l.globalExclusive = false
	}
	l.entry.globalSharedCount++
	l.globalHeld = true
	return nil
}

func (l *posixFileLock) unlockGlobal() error {
	l.entry.mu.Lock()
	defer l.entry.mu.Unlock()

	if !l.globalHeld {
		return nil
	}
	if l.globalExclusive {
		lk := unix.Flock_t{
			Type:   unix.F_UNLCK,
			Whence: unix.SEEK_SET,
			Start:  lockOffsetGlobal,
			Len:    1,
		}
		err := fcntlFlockRetry(l.entry.fd, unix.F_SETLK, &lk)
		l.entry.globalExclusive = false
		l.globalExclusive = false
		l.globalHeld = false
		if err != nil {
			return fmt.Errorf("%w: fcntl unlockGlobal: %w", ErrSystemCall, err)
		}
		return nil
	}
	l.globalHeld = false
	l.entry.globalSharedCount--
	if l.entry.globalSharedCount > 0 {
		return nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_UNLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetGlobal,
		Len:    1,
	}
	if err := fcntlFlockRetry(l.entry.fd, unix.F_SETLK, &lk); err != nil {
		return fmt.Errorf("%w: fcntl unlockGlobal: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *posixFileLock) tryLockWorker(slot int) (bool, error) {
	l.entry.mu.Lock()
	defer l.entry.mu.Unlock()

	if _, busy := l.entry.localWorkers[slot]; busy {
		return false, nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_WRLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetWorker(slot),
		Len:    1,
	}
	err := fcntlFlockRetry(l.entry.fd, unix.F_SETLK, &lk)
	if err != nil {
		if isLockContention(err) {
			return false, nil
		}
		return false, fmt.Errorf("%w: fcntl tryLockWorker: %w", ErrSystemCall, err)
	}
	l.entry.localWorkers[slot] = struct{}{}
	l.workerSlot = slot
	return true, nil
}

func (l *posixFileLock) unlockWorker(slot int) error {
	l.entry.mu.Lock()
	defer l.entry.mu.Unlock()

	if slot <= 0 {
		return nil
	}
	if _, ok := l.entry.localWorkers[slot]; !ok {
		return nil
	}
	delete(l.entry.localWorkers, slot)
	if l.workerSlot == slot {
		l.workerSlot = 0
	}
	lk := unix.Flock_t{
		Type:   unix.F_UNLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetWorker(slot),
		Len:    1,
	}
	if err := fcntlFlockRetry(l.entry.fd, unix.F_SETLK, &lk); err != nil {
		return fmt.Errorf("%w: fcntl unlockWorker: %w", ErrSystemCall, err)
	}
	return nil
}

func (l *posixFileLock) isWorkerAlive(slot int) (bool, error) {
	l.entry.mu.Lock()
	defer l.entry.mu.Unlock()

	if _, alive := l.entry.localWorkers[slot]; alive {
		return true, nil
	}
	lk := unix.Flock_t{
		Type:   unix.F_WRLCK,
		Whence: unix.SEEK_SET,
		Start:  lockOffsetWorker(slot),
		Len:    1,
	}
	if err := fcntlFlockRetry(l.entry.fd, unix.F_GETLK, &lk); err != nil {
		return false, fmt.Errorf("%w: fcntl isWorkerAlive: %w", ErrSystemCall, err)
	}
	return lk.Type != unix.F_UNLCK, nil
}

func (l *posixFileLock) close() error {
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
	if l.ownsEntry && l.entry != nil {
		if err := releaseInodeEntry(l.entry); err != nil {
			errs = append(errs, err)
		}
		l.entry = nil
	}
	return errors.Join(errs...)
}

func readFilePrefixViaInodeTable(path string, buf []byte) (int, int64, error) {
	inodeTableMu.Lock()
	defer inodeTableMu.Unlock()

	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, 0, wrapUnixOpenErr(err, path)
	}
	key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	if entry, ok := inodeTable[key]; ok {
		var st2 unix.Stat_t
		if err := unix.Fstat(entry.fd, &st2); err != nil {
			return 0, 0, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
		}
		n, err := preadAll(entry.fd, buf, 0)
		return n, st2.Size, err
	}

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, wrapUnixOpenErr(err, path)
	}
	defer unix.Close(fd)

	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil {
		return 0, 0, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
	}
	n, err := preadAll(fd, buf, 0)
	return n, st2.Size, err
}

func preadAll(fd int, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := unix.Pread(fd, buf[total:], off+int64(total))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return total, fmt.Errorf("%w: pread: %w", ErrSystemCall, err)
		}
		if n == 0 {
			break
		}
		total += n
	}
	return total, nil
}

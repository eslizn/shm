//go:build unix

package shm

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type regionHandle uintptr

func wrapUnixOpenErr(err error, path string) error {
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: %s: %w", ErrNotFound, path, err)
	}
	if errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("%w: %s: %w", ErrAlreadyExists, path, err)
	}
	return fmt.Errorf("%w: open %s: %w", ErrSystemCall, path, err)
}

func ftruncateRetry(fd int, size int64) error {
	for {
		err := unix.Ftruncate(fd, size)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func openUnixFileOFD(path string, opt *regionOptions) (fd int, err error) {
	perm := uint32(opt.perm & 0o777)
	if opt.readOnly {
		fd, err = unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return -1, wrapUnixOpenErr(err, path)
		}
		return fd, nil
	}
	if opt.createOnly {
		fd, err = unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, perm)
		if err != nil {
			return -1, wrapUnixOpenErr(err, path)
		}
		if opt.permSet {
			if err := unix.Fchmod(fd, perm); err != nil {
				_ = unix.Close(fd)
				return -1, fmt.Errorf("%w: fchmod: %w", ErrSystemCall, err)
			}
		}
		return fd, nil
	}
	if opt.openOnly {
		fd, err = unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			return -1, wrapUnixOpenErr(err, path)
		}
		return fd, nil
	}
	if opt.permSet {
		fd, err = unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, perm)
		if err == nil {
			if err := unix.Fchmod(fd, perm); err != nil {
				_ = unix.Close(fd)
				return -1, fmt.Errorf("%w: fchmod: %w", ErrSystemCall, err)
			}
			return fd, nil
		}
		if !errors.Is(err, unix.EEXIST) {
			return -1, wrapUnixOpenErr(err, path)
		}
		fd, err = unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, perm)
		if err != nil {
			return -1, wrapUnixOpenErr(err, path)
		}
		return fd, nil
	}
	fd, err = unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC, perm)
	if err != nil {
		return -1, wrapUnixOpenErr(err, path)
	}
	return fd, nil
}

func openRegionWithInit(path string, size int64, opt *regionOptions, initFn func(data []byte, created *bool, lk fileLock) error) (*Region, error) {
	if size <= 0 || uint64(size) > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: size %d out of range", ErrInvalidSize, size)
	}
	if err := os.MkdirAll(filepath.Dir(path), defaultDirPerm); err != nil {
		return nil, fmt.Errorf("%w: mkdir %s: %w", ErrSystemCall, filepath.Dir(path), err)
	}

	if useOFDLocks() {
		r, retryPOSIX, err := openRegionUnixOFD(path, size, opt, initFn)
		if !retryPOSIX {
			return r, err
		}
	}
	return openRegionUnixPOSIX(path, size, opt, initFn)
}

func openRegionUnixOFD(path string, size int64, opt *regionOptions, initFn func(data []byte, created *bool, lk fileLock) error) (*Region, bool, error) {
	fd, err := openUnixFileOFD(path, opt)
	if err != nil {
		return nil, false, err
	}
	lk := newPlatformFileLock(fd, path, opt.readOnly, nil)
	if err := lk.lockInit(!opt.readOnly); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EINVAL) {
			disableOFDLocks()
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("%w: lockInit: %w", ErrSystemCall, err)
	}
	r, err := mapAndInitUnix(fd, path, size, opt, lk, true, initFn)
	if err != nil {
		_ = lk.close()
		_ = unix.Close(fd)
		return nil, false, err
	}
	return r, false, nil
}

func openRegionUnixPOSIX(path string, size int64, opt *regionOptions, initFn func(data []byte, created *bool, lk fileLock) error) (*Region, error) {
	flags := unix.O_RDWR
	if opt.readOnly {
		flags = unix.O_RDONLY
	} else if !opt.openOnly {
		flags |= unix.O_CREAT
	}
	if opt.createOnly {
		flags |= unix.O_EXCL
	}
	entry, _, err := acquireInodeEntry(path, flags, uint32(opt.perm&0o777), opt.permSet, opt.createOnly, opt.openOnly, opt.readOnly)
	if err != nil {
		return nil, err
	}
	lk := newPosixFileLock(entry, opt.readOnly, true)
	if err := lk.lockInit(!opt.readOnly); err != nil {
		_ = lk.close()
		return nil, err
	}
	r, err := mapAndInitUnix(entry.fd, path, size, opt, lk, false, initFn)
	if err != nil {
		_ = lk.close()
		return nil, err
	}
	return r, nil
}

func mapAndInitUnix(fd int, path string, size int64, opt *regionOptions, lk fileLock, ownsFD bool, initFn func(data []byte, created *bool, lk fileLock) error) (*Region, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
	}

	created := false
	if stat.Size != size {
		if opt.readOnly {
			return nil, fmt.Errorf("%w: file size %d, expected %d", ErrInvalidSize, stat.Size, size)
		}
		if stat.Size > 0 && !opt.force {
			return nil, fmt.Errorf("%w: file size %d, expected %d", ErrInvalidSize, stat.Size, size)
		}
		if stat.Size > 0 {
			// Never truncate a file that another live handle still maps: SIGBUS / data loss.
			if err := ensureExclusiveAccess(lk); err != nil {
				return nil, err
			}
			if err := ftruncateRetry(fd, 0); err != nil {
				return nil, fmt.Errorf("%w: ftruncate(0): %w", ErrSystemCall, err)
			}
		}
		if err := ftruncateRetry(fd, size); err != nil {
			return nil, fmt.Errorf("%w: ftruncate(%d): %w", ErrSystemCall, size, err)
		}
		if opt.preallocate {
			if err := preallocateFile(fd, size); err != nil {
				return nil, fmt.Errorf("%w: fallocate(%d): %w", ErrSystemCall, size, err)
			}
		}
		created = true
	}

	prot := unix.PROT_READ | unix.PROT_WRITE
	if opt.readOnly {
		prot = unix.PROT_READ
	}
	data, err := unix.Mmap(fd, 0, int(size), prot, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("%w: mmap: %w", ErrSystemCall, err)
	}

	if initFn != nil {
		if err := initFn(data, &created, lk); err != nil {
			_ = unix.Munmap(data)
			return nil, err
		}
	}

	// Every handle holds the global lock shared for its whole lifetime so that WithForce
	// rebuilds and cold-restart repairs can detect live peers (idempotent for rings,
	// which already took it while registering their worker).
	if err := lk.lockGlobalShared(); err != nil {
		_ = unix.Munmap(data)
		return nil, err
	}

	if err := lk.unlockInit(); err != nil {
		_ = unix.Munmap(data)
		return nil, err
	}

	r := &Region{
		data:        data,
		path:        path,
		size:        int(size),
		created:     created,
		readOnly:    opt.readOnly,
		syncOnClose: opt.syncOnClose,
		fd:          -1,
		lock:        lk,
	}
	if ownsFD {
		r.fd = fd
	}
	return r, nil
}

func readFilePrefix(path string, buf []byte) (int, int64, error) {
	if !useOFDLocks() {
		return readFilePrefixViaInodeTable(path, buf)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, wrapUnixOpenErr(err, path)
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, 0, fmt.Errorf("%w: fstat: %w", ErrSystemCall, err)
	}
	n, err := preadAll(fd, buf, 0)
	return n, st.Size, err
}

func platformFlush(r *Region) error {
	if err := unix.Msync(r.data, unix.MS_SYNC); err != nil {
		return fmt.Errorf("%w: msync: %w", ErrSystemCall, err)
	}
	return nil
}

func platformClose(r *Region) error {
	var errs []error
	if r.syncOnClose && !r.readOnly && len(r.data) > 0 {
		if err := platformFlush(r); err != nil {
			errs = append(errs, err)
		}
	}
	if len(r.data) > 0 {
		if err := unix.Munmap(r.data); err != nil {
			errs = append(errs, fmt.Errorf("%w: munmap: %w", ErrSystemCall, err))
		}
	}
	if r.lock != nil {
		if err := r.lock.close(); err != nil {
			errs = append(errs, err)
		}
		r.lock = nil
	}
	if r.fd >= 0 {
		if err := unix.Close(r.fd); err != nil {
			errs = append(errs, fmt.Errorf("%w: close fd: %w", ErrSystemCall, err))
		}
		r.fd = -1
	}
	return errors.Join(errs...)
}

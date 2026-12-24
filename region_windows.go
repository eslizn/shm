//go:build windows

package shm

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

type regionHandle = windows.Handle

const defaultPreallocate = false

func defaultFinder(name string) string {
	if dir := os.Getenv(envShmDir); dir != "" {
		return filepath.Join(dir, name)
	}
	return filepath.Join(os.TempDir(), name)
}

func wrapWinOpenErr(err error, path string) error {
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return fmt.Errorf("%w: %s: %w", ErrNotFound, path, err)
	}
	if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("%w: %s: %w", ErrAlreadyExists, path, err)
	}
	return fmt.Errorf("%w: open %s: %w", ErrSystemCall, path, err)
}

func setWinFileSize(fp windows.Handle, size int64) error {
	high := int32(uint64(size) >> 32)
	low := int32(uint64(size))
	if _, err := windows.SetFilePointer(fp, low, &high, windows.FILE_BEGIN); err != nil {
		return fmt.Errorf("%w: SetFilePointer(%d): %w", ErrSystemCall, size, err)
	}
	if err := windows.SetEndOfFile(fp); err != nil {
		return fmt.Errorf("%w: SetEndOfFile(%d): %w", ErrSystemCall, size, err)
	}
	return nil
}

func winFileSize(fp windows.Handle) (int64, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fp, &info); err != nil {
		return 0, fmt.Errorf("%w: GetFileInformationByHandle: %w", ErrSystemCall, err)
	}
	return (int64(info.FileSizeHigh) << 32) | int64(info.FileSizeLow), nil
}

func openRegionWithInit(path string, size int64, opt *regionOptions, initFn func(data []byte, created *bool, lk fileLock) error) (*Region, error) {
	if size <= 0 || uint64(size) > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: size %d out of range", ErrInvalidSize, size)
	}
	if err := os.MkdirAll(filepath.Dir(path), defaultDirPerm); err != nil {
		return nil, fmt.Errorf("%w: mkdir %s: %w", ErrSystemCall, filepath.Dir(path), err)
	}

	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid path %q: %w", ErrInvalidOption, path, err)
	}

	access := uint32(windows.GENERIC_READ | windows.GENERIC_WRITE)
	if opt.readOnly {
		access = windows.GENERIC_READ
	}
	disposition := uint32(windows.OPEN_ALWAYS)
	if opt.createOnly {
		disposition = windows.CREATE_NEW
	} else if opt.openOnly {
		disposition = windows.OPEN_EXISTING
	}

	fp, err := windows.CreateFile(
		ptr,
		access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		disposition,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, wrapWinOpenErr(err, path)
	}

	lk := newWinFileLock(fp, opt.readOnly)
	if err := lk.lockInit(!opt.readOnly); err != nil {
		_ = windows.CloseHandle(fp)
		return nil, err
	}

	cleanup := func() {
		_ = lk.close()
		_ = windows.CloseHandle(fp)
	}

	curSize, err := winFileSize(fp)
	if err != nil {
		cleanup()
		return nil, err
	}

	created := false
	if curSize != size {
		if opt.readOnly {
			cleanup()
			return nil, fmt.Errorf("%w: file size %d, expected %d", ErrInvalidSize, curSize, size)
		}
		if curSize > 0 && !opt.force {
			cleanup()
			return nil, fmt.Errorf("%w: file size %d, expected %d", ErrInvalidSize, curSize, size)
		}
		if curSize > 0 {
			// Never truncate a file that another live handle still maps.
			if err := ensureExclusiveAccess(lk); err != nil {
				cleanup()
				return nil, err
			}
			if err := setWinFileSize(fp, 0); err != nil {
				cleanup()
				return nil, err
			}
		}
		if err := setWinFileSize(fp, size); err != nil {
			cleanup()
			return nil, err
		}
		created = true
	}

	prot := uint32(windows.PAGE_READWRITE)
	mapAccess := uint32(windows.FILE_MAP_READ | windows.FILE_MAP_WRITE)
	if opt.readOnly {
		prot = windows.PAGE_READONLY
		mapAccess = windows.FILE_MAP_READ
	}

	mapping, err := windows.CreateFileMapping(
		fp,
		nil,
		prot,
		uint32(uint64(size)>>32),
		uint32(uint64(size)),
		nil,
	)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("%w: CreateFileMapping: %w", ErrSystemCall, err)
	}
	defer windows.CloseHandle(mapping)

	addr, err := windows.MapViewOfFile(mapping, mapAccess, 0, 0, uintptr(size))
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("%w: MapViewOfFile: %w", ErrSystemCall, err)
	}

	// Indirect conversion through *unsafe.Pointer avoids go vet unsafeptr warnings.
	basePtr := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
	data := unsafe.Slice((*byte)(basePtr), int(size))

	if initFn != nil {
		if err := initFn(data, &created, lk); err != nil {
			_ = windows.UnmapViewOfFile(addr)
			cleanup()
			return nil, err
		}
	}

	// Every handle holds the global lock shared for its whole lifetime so that WithForce
	// rebuilds and cold-restart repairs can detect live peers.
	if err := lk.lockGlobalShared(); err != nil {
		_ = windows.UnmapViewOfFile(addr)
		cleanup()
		return nil, err
	}

	if err := lk.unlockInit(); err != nil {
		_ = windows.UnmapViewOfFile(addr)
		cleanup()
		return nil, err
	}

	r := &Region{
		data:        data,
		addr:        addr,
		handle:      fp,
		path:        path,
		size:        int(size),
		created:     created,
		readOnly:    opt.readOnly,
		syncOnClose: opt.syncOnClose,
		lock:        lk,
	}
	return r, nil
}

func readFilePrefix(path string, buf []byte) (int, int64, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid path %q: %w", ErrInvalidOption, path, err)
	}
	fp, err := windows.CreateFile(
		ptr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return 0, 0, wrapWinOpenErr(err, path)
	}
	defer windows.CloseHandle(fp)

	fsize, err := winFileSize(fp)
	if err != nil {
		return 0, 0, err
	}
	total := 0
	for total < len(buf) {
		var done uint32
		err := windows.ReadFile(fp, buf[total:], &done, nil)
		total += int(done)
		if err != nil {
			if errors.Is(err, windows.ERROR_HANDLE_EOF) {
				break
			}
			return total, fsize, fmt.Errorf("%w: ReadFile: %w", ErrSystemCall, err)
		}
		if done == 0 {
			break
		}
	}
	return total, fsize, nil
}

func platformFlush(r *Region) error {
	var errs []error
	if err := windows.FlushViewOfFile(r.addr, uintptr(r.size)); err != nil {
		errs = append(errs, fmt.Errorf("%w: FlushViewOfFile: %w", ErrSystemCall, err))
	}
	if r.handle != 0 && r.handle != windows.InvalidHandle {
		if err := windows.FlushFileBuffers(r.handle); err != nil {
			errs = append(errs, fmt.Errorf("%w: FlushFileBuffers: %w", ErrSystemCall, err))
		}
	}
	return errors.Join(errs...)
}

func platformClose(r *Region) error {
	var errs []error
	if r.syncOnClose && !r.readOnly && len(r.data) > 0 {
		if err := platformFlush(r); err != nil {
			errs = append(errs, err)
		}
	}
	if r.addr != 0 {
		if err := windows.UnmapViewOfFile(r.addr); err != nil {
			errs = append(errs, fmt.Errorf("%w: UnmapViewOfFile: %w", ErrSystemCall, err))
		}
		r.addr = 0
	}
	if r.lock != nil {
		if err := r.lock.close(); err != nil {
			errs = append(errs, err)
		}
		r.lock = nil
	}
	if r.handle != 0 && r.handle != windows.InvalidHandle {
		if err := windows.CloseHandle(r.handle); err != nil {
			errs = append(errs, fmt.Errorf("%w: CloseHandle: %w", ErrSystemCall, err))
		}
		r.handle = 0
	}
	return errors.Join(errs...)
}

package shm

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
)

// Region is a handle to a dynamically sized shared memory byte mapping.
type Region struct {
	data        []byte
	path        string
	size        int
	created     bool
	readOnly    bool
	syncOnClose bool
	closed      atomic.Bool
	lock        fileLock

	// Unix-specific fd (unused / -1 when managed by inodeLockTable or closed).
	fd int

	// Windows-specific fields (zero on Unix).
	addr   uintptr
	handle regionHandle
}

// OpenRegion creates or opens a shared memory byte region of the given size.
func OpenRegion(size int64, opts ...Option) (*Region, error) {
	opt, err := collectRegionOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := opt.validate(""); err != nil {
		return nil, err
	}
	return openRegionWithInit(opt.finder(opt.name), size, opt, false, nil)
}

// Remove unlinks the backing shared memory file for the given logical name.
// Existing mappings continue operating until all handles close (on Windows,
// recreation under the same name requires all handles to close first).
func Remove(name string, opts ...Option) error {
	opt, err := collectRegionOptions(opts)
	if err != nil {
		return err
	}
	if err := opt.validate(name); err != nil {
		return err
	}
	path := opt.finder(opt.name)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, path)
		}
		return fmt.Errorf("%w: remove %s: %w", ErrSystemCall, path, err)
	}
	return nil
}

// Bytes returns the mapped byte slice, or nil if the Region has been closed.
func (r *Region) Bytes() []byte {
	if r == nil || r.closed.Load() {
		return nil
	}
	return r.data
}

// Size returns the mapped size in bytes.
func (r *Region) Size() int {
	if r == nil {
		return 0
	}
	return r.size
}

// Path returns the resolved backing file path.
func (r *Region) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// Created reports whether this call created or force-rebuilt the backing file.
func (r *Region) Created() bool {
	if r == nil {
		return false
	}
	return r.created
}

// Reset zeroes the entire mapped region in place without heap allocation.
func (r *Region) Reset() error {
	if r == nil || r.closed.Load() {
		return ErrClosed
	}
	if r.readOnly {
		return ErrReadOnly
	}
	clear(r.data)
	return nil
}

// Flush synchronously persists dirty pages to the backing file.
func (r *Region) Flush() error {
	if r == nil || r.closed.Load() {
		return ErrClosed
	}
	if r.readOnly {
		return ErrReadOnly
	}
	return platformFlush(r)
}

// Close unmaps the region and releases any associated locks and file descriptors.
// Close is safe to call multiple times (idempotent).
func (r *Region) Close() error {
	if r == nil {
		return nil
	}
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	return platformClose(r)
}

// Unlink removes the backing shared memory file without closing this handle.
func (r *Region) Unlink() error {
	if r == nil || r.path == "" {
		return ErrClosed
	}
	if err := os.Remove(r.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, r.path)
		}
		return fmt.Errorf("%w: unlink %s: %w", ErrSystemCall, r.path, err)
	}
	return nil
}

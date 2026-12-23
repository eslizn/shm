package shm

import (
	"reflect"
	"unsafe"
)

// Object is a typed handle over a shared memory Region storing a single POD value of type T.
type Object[T any] struct {
	region *Region
	ptr    *T
}

// New creates or opens a shared memory object of POD type T.
// Named types default to typ.Name() when WithName is omitted; anonymous types require WithName.
func New[T any](opts ...Option) (*Object[T], error) {
	size, err := Sizeof[T]()
	if err != nil {
		return nil, err
	}
	opt, err := collectRegionOptions(opts)
	if err != nil {
		return nil, err
	}
	fallbackName := reflect.TypeFor[T]().Name()
	if err := opt.validate(fallbackName); err != nil {
		return nil, err
	}
	r, err := openRegionWithInit(opt.finder(opt.name), int64(size), opt, false, nil)
	if err != nil {
		return nil, err
	}
	return &Object[T]{
		region: r,
		ptr:    (*T)(unsafe.Pointer(&r.data[0])),
	}, nil
}

// Data returns a pointer to the shared T value, or nil if the Object has been closed.
func (o *Object[T]) Data() *T {
	if o == nil || o.region == nil || o.region.closed.Load() {
		return nil
	}
	return o.ptr
}

// Reset zeroes the shared memory backing T in place without heap allocation.
func (o *Object[T]) Reset() error {
	if o == nil || o.region == nil {
		return ErrClosed
	}
	return o.region.Reset()
}

// Flush synchronously persists dirty pages to the backing file.
func (o *Object[T]) Flush() error {
	if o == nil || o.region == nil {
		return ErrClosed
	}
	return o.region.Flush()
}

// Close unmaps the shared memory object (idempotent).
func (o *Object[T]) Close() error {
	if o == nil || o.region == nil {
		return nil
	}
	return o.region.Close()
}

// Unlink removes the backing shared memory file.
func (o *Object[T]) Unlink() error {
	if o == nil || o.region == nil {
		return ErrClosed
	}
	return o.region.Unlink()
}

// Created reports whether this handle created or force-rebuilt the backing file.
func (o *Object[T]) Created() bool {
	if o == nil || o.region == nil {
		return false
	}
	return o.region.Created()
}

// Size returns the mapped size in bytes.
func (o *Object[T]) Size() int {
	if o == nil || o.region == nil {
		return 0
	}
	return o.region.Size()
}

// Path returns the resolved backing file path.
func (o *Object[T]) Path() string {
	if o == nil || o.region == nil {
		return ""
	}
	return o.region.Path()
}

// Region returns the underlying Region handle.
func (o *Object[T]) Region() *Region {
	if o == nil {
		return nil
	}
	return o.region
}

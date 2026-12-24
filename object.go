package shm

import (
	"fmt"
	"reflect"
	"sync/atomic"
	"unsafe"
)

const (
	objectHeaderSize        = 64
	objectVersion    uint32 = 1
	objectStateReady uint32 = 2
)

var magicObject = [8]byte{'S', 'H', 'M', 'O', 'B', 'J', 0, 0}

// objectHeader prefixes every Object[T] mapping so that attaching with a different T
// (or to a file that is not an Object at all) is detected instead of silently
// reinterpreting foreign bytes.
type objectHeader struct {
	Magic    [8]byte
	Version  uint32
	State    atomic.Uint32
	TypeHash uint64
	Size     uint64
	_        [32]byte
}

func init() {
	if unsafe.Sizeof(objectHeader{}) != objectHeaderSize {
		panic("shm: objectHeader size mismatch")
	}
}

func validateObjectHeader(h *objectHeader, typeHash, size uint64) error {
	if h.Magic != magicObject || h.Version != objectVersion || h.State.Load() != objectStateReady {
		return fmt.Errorf("%w: invalid object header", ErrCorrupted)
	}
	if h.TypeHash != typeHash || h.Size != size {
		return fmt.Errorf("%w: object type hash 0x%x size %d != 0x%x size %d", ErrLayoutMismatch, h.TypeHash, h.Size, typeHash, size)
	}
	return nil
}

func writeObjectHeader(data []byte, typeHash, size uint64) {
	clear(data)
	h := (*objectHeader)(unsafe.Pointer(&data[0]))
	h.Magic = magicObject
	h.Version = objectVersion
	h.TypeHash = typeHash
	h.Size = size
	h.State.Store(objectStateReady)
}

// Object is a typed handle over a shared memory Region storing a single POD value of type T.
// The mapping starts with a 64-byte header (magic, version, type hash, size); the value
// itself lives at offset 64.
type Object[T any] struct {
	region *Region
	ptr    *T
}

// New creates or opens a shared memory object of POD type T.
// Named types default to typ.Name() when WithName is omitted; anonymous types require WithName.
// Opening an existing object created for a different type returns ErrLayoutMismatch
// (or rebuilds it with WithForce when no other live handle is attached).
func New[T any](opts ...Option) (*Object[T], error) {
	size, err := Sizeof[T]()
	if err != nil {
		return nil, err
	}
	opt, err := collectRegionOptions(opts)
	if err != nil {
		return nil, err
	}
	typ := reflect.TypeFor[T]()
	fallbackName := typ.Name()
	if fallbackName == "" && opt.name == "" {
		return nil, fmt.Errorf("%w: anonymous type %s requires WithName", ErrInvalidOption, typ)
	}
	if err := opt.validate(fallbackName); err != nil {
		return nil, err
	}
	typeHash := typeHashOf(typ)
	r, err := openRegionWithInit(opt.finder(opt.name), int64(objectHeaderSize+size), opt, func(data []byte, created *bool, lk fileLock) error {
		hdr := (*objectHeader)(unsafe.Pointer(&data[0]))
		if !*created {
			vErr := validateObjectHeader(hdr, typeHash, uint64(size))
			if vErr == nil {
				return nil
			}
			if !opt.force {
				return vErr
			}
			if err := ensureExclusiveAccess(lk); err != nil {
				return err
			}
			*created = true
		}
		if opt.readOnly {
			return fmt.Errorf("%w: object is not initialized", ErrCorrupted)
		}
		writeObjectHeader(data, typeHash, uint64(size))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Object[T]{
		region: r,
		ptr:    (*T)(unsafe.Pointer(&r.data[objectHeaderSize])),
	}, nil
}

// Data returns a pointer to the shared T value, or nil if the Object has been closed.
func (o *Object[T]) Data() *T {
	if o == nil || o.region == nil || o.region.closed.Load() {
		return nil
	}
	return o.ptr
}

// Reset zeroes the shared value T in place without heap allocation (the header is preserved).
func (o *Object[T]) Reset() error {
	if o == nil || o.region == nil || !o.region.enter() {
		return ErrClosed
	}
	defer o.region.exit()
	if o.region.readOnly {
		return ErrReadOnly
	}
	clear(o.region.data[objectHeaderSize:])
	return nil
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

// Size returns the size in bytes of the shared value T (excluding the 64-byte header).
func (o *Object[T]) Size() int {
	if o == nil || o.region == nil {
		return 0
	}
	return o.region.Size() - objectHeaderSize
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

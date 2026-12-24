package shm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"unsafe"
)

const (
	ringMinCapacity uint64 = 2
)

// Ring is a cross-process, lock-free, fixed-capacity generic ring queue backed by shared memory.
// T must be a non-zero-sized POD type containing no pointers or reference types.
//
// In ModeSPSC (with autoRecover, the default) the producer and consumer roles are exclusive across
// all attached handles: the first handle that pushes (pops) owns the producer (consumer) role until
// it is closed or its process dies; other handles get ErrRoleTaken. A single handle may hold both.
type Ring[T any] struct {
	ringCore
	elemSize   uint64
	slotValOff uint64
}

// WriteSlot represents a zero-copy reserved producer slot in Ring[T].
// Call Commit to publish or Cancel to abort the reservation.
// WriteSlot is a value handle (zero heap allocations); do not copy it after creation
// (pass *WriteSlot[T] if forwarding to a helper function).
type WriteSlot[T any] struct {
	ring *Ring[T]
	ptr  *T
	pos  uint64
}

// Valid reports whether the slot is still active (not committed, cancelled, or closed).
func (s *WriteSlot[T]) Valid() bool {
	return s != nil && s.ring != nil && !s.ring.closed.Load()
}

// Value returns a pointer directly into shared memory for writing the element,
// or nil if the slot has already been committed/cancelled or the ring is closed.
func (s *WriteSlot[T]) Value() *T {
	if s == nil || s.ring == nil || s.ring.closed.Load() {
		return nil
	}
	return s.ptr
}

// Commit publishes the reserved element so consumers can observe it (idempotent).
// It returns ErrClosed if the ring was closed before the commit (the reservation is abandoned
// and later reclaimed by crash recovery).
func (s *WriteSlot[T]) Commit() error {
	if s == nil || s.ring == nil {
		return nil
	}
	r := s.ring
	pos := s.pos
	s.ring = nil
	s.ptr = nil
	if !r.enter(&r.prod) {
		return ErrClosed
	}
	if r.mode == ModeSPSC && !r.overwrite {
		r.prod.busy = false
		r.hdr.Tail.Store(pos + 1)
	} else {
		r.commitSlow(pos)
	}
	r.exit(&r.prod)
	return nil
}

//go:noinline
func (r *Ring[T]) commitSlow(pos uint64) {
	base := r.slotBase(pos & r.mask)
	if r.mode == ModeMPMC {
		r.commitMPMC(pos, base)
		return
	}
	r.prod.busy = false
	r.commitOW(pos, base)
}

// Cancel aborts the reservation without publishing data (idempotent).
func (s *WriteSlot[T]) Cancel() {
	if s == nil || s.ring == nil {
		return
	}
	r := s.ring
	pos := s.pos
	s.ring = nil
	s.ptr = nil
	if !r.enter(&r.prod) {
		return
	}
	switch {
	case r.mode == ModeSPSC && !r.overwrite:
		r.prod.busy = false
	case r.mode == ModeMPMC:
		r.cancelMPMC(pos, r.slotBase(pos&r.mask))
	default:
		r.prod.busy = false
		r.cancelOW(pos, r.slotBase(pos&r.mask))
	}
	r.exit(&r.prod)
}

// ReadSlot represents a zero-copy pinned consumer slot in Ring[T].
// Call Release when finished reading to recycle the slot.
// ReadSlot is a value handle (zero heap allocations); do not copy it after creation
// (pass *ReadSlot[T] if forwarding to a helper function).
type ReadSlot[T any] struct {
	ring *Ring[T]
	ptr  *T
	pos  uint64
}

// Valid reports whether the slot is still active (not released or closed).
func (s *ReadSlot[T]) Valid() bool {
	return s != nil && s.ring != nil && !s.ring.closed.Load()
}

// Value returns a pointer directly into shared memory for reading the element,
// or nil if the slot has already been released or the ring is closed.
func (s *ReadSlot[T]) Value() *T {
	if s == nil || s.ring == nil || s.ring.closed.Load() {
		return nil
	}
	return s.ptr
}

// Release releases the pinned slot and advances/recycles it for producers (idempotent).
func (s *ReadSlot[T]) Release() {
	if s == nil || s.ring == nil {
		return
	}
	r := s.ring
	pos := s.pos
	s.ring = nil
	s.ptr = nil
	if !r.enter(&r.cons) {
		return
	}
	if r.mode == ModeSPSC && !r.overwrite {
		r.cons.busy = false
		r.hdr.Head.Store(pos + 1)
	} else {
		r.releaseSlow(pos)
	}
	r.exit(&r.cons)
}

//go:noinline
func (r *Ring[T]) releaseSlow(pos uint64) {
	base := r.slotBase(pos & r.mask)
	if r.mode == ModeMPMC {
		r.releaseMPMC(pos, base)
		return
	}
	r.cons.busy = false
	r.releaseOW(pos, base)
}

func computeTypedRingSpec[T any](capacity uint64, opt *ringOptions) (ringSpec, uint64, error) {
	if !isPowerOfTwo(capacity) || capacity < ringMinCapacity {
		return ringSpec{}, 0, fmt.Errorf("%w: capacity %d must be a power of 2 >= %d", ErrInvalidSize, capacity, ringMinCapacity)
	}
	if opt.mode == ModeMPSC {
		return ringSpec{}, 0, fmt.Errorf("%w: Ring[T] supports ModeSPSC and ModeMPMC (use ByteRing for ModeMPSC)", ErrInvalidOption)
	}
	if opt.mode != ModeSPSC && opt.mode != ModeMPMC {
		return ringSpec{}, 0, fmt.Errorf("%w: invalid ring mode %s", ErrInvalidOption, opt.mode)
	}
	if opt.overwrite && opt.mode != ModeSPSC {
		return ringSpec{}, 0, fmt.Errorf("%w: WithOverwrite is only supported in ModeSPSC", ErrInvalidOption)
	}

	t := reflect.TypeFor[T]()
	if err := validatePODType(t); err != nil {
		return ringSpec{}, 0, err
	}
	elemSize := uint64(t.Size())
	elemAlign := uint64(t.Align())

	var flags uint32
	if opt.overwrite {
		flags |= ringFlagOverwrite
	}
	if opt.paddedSlots {
		flags |= ringFlagPaddedSlots
	}
	if opt.autoRecover {
		flags |= ringFlagAutoRecover
	}

	var slotValOff uint64
	var slotStride uint64
	if opt.mode == ModeSPSC && !opt.overwrite {
		slotValOff = 0
		if opt.paddedSlots {
			slotStride = alignUp(elemSize, cacheLineSize)
		} else {
			slotStride = elemSize
		}
	} else {
		slotValOff = alignUp(16, elemAlign) // seq(8) + owner(8) + aligned T
		baseAlign := elemAlign
		if baseAlign < 8 {
			baseAlign = 8
		}
		if opt.paddedSlots {
			slotStride = alignUp(slotValOff+elemSize, cacheLineSize)
		} else {
			slotStride = alignUp(slotValOff+elemSize, baseAlign)
		}
	}

	dataOff := calcDataOffset(opt.recoveryCfg.MaxWorkers)
	dataLen := capacity * slotStride
	if capacity != 0 && dataLen/capacity != slotStride {
		return ringSpec{}, 0, fmt.Errorf("%w: ring data size overflow", ErrInvalidSize)
	}
	totalSize := dataOff + dataLen
	if totalSize < dataOff {
		return ringSpec{}, 0, fmt.Errorf("%w: ring total size overflow", ErrInvalidSize)
	}

	return ringSpec{
		magic:      magicTypedRing,
		kind:       ringKindTyped,
		mode:       opt.mode,
		flags:      flags,
		maxWorkers: opt.recoveryCfg.MaxWorkers,
		capacity:   capacity,
		slotCount:  capacity,
		elemSize:   elemSize,
		elemAlign:  elemAlign,
		slotStride: slotStride,
		dataOffset: dataOff,
		totalSize:  totalSize,
		typeHash:   typeHashOf(t),
	}, slotValOff, nil
}

// NewRing creates or opens a typed shared-memory lock-free Ring[T].
// Capacity must be a power of 2 >= 2 (or 0 when WithOpenOnly is set to auto-discover).
func NewRing[T any](capacity uint64, opts ...RingOption) (*Ring[T], error) {
	opt, err := collectRingOptions(opts)
	if err != nil {
		return nil, err
	}
	fallbackName := reflect.TypeFor[T]().Name()
	if err := opt.validate(fallbackName); err != nil {
		return nil, err
	}
	if capacity == 0 && opt.openOnly {
		return attachRingWithOptions[T](opt)
	}
	return openRingWithOptions[T](capacity, opt)
}

// AttachRing attaches to an existing Ring[T] and auto-discovers capacity, mode, and flags
// from the header. Any explicitly passed RingOption conflicting with the header returns ErrLayoutMismatch.
func AttachRing[T any](opts ...RingOption) (*Ring[T], error) {
	opt, err := collectRingOptions(opts)
	if err != nil {
		return nil, err
	}
	opt.openOnly = true
	fallbackName := reflect.TypeFor[T]().Name()
	if err := opt.validate(fallbackName); err != nil {
		return nil, err
	}
	return attachRingWithOptions[T](opt)
}

func attachRingWithOptions[T any](opt *ringOptions) (*Ring[T], error) {
	path := opt.finder(opt.name)
	meta, err := sniffRingHeader(path, magicTypedRing)
	if err != nil {
		return nil, err
	}
	if meta.kind != ringKindTyped {
		return nil, fmt.Errorf("%w: expected typed ring, got kind %d", ErrLayoutMismatch, meta.kind)
	}
	if opt.modeSet && opt.mode != meta.mode {
		return nil, fmt.Errorf("%w: mode %s != %s", ErrLayoutMismatch, opt.mode, meta.mode)
	}
	opt.mode = meta.mode

	hdrOverwrite := (meta.flags & ringFlagOverwrite) != 0
	if opt.overwriteSet && opt.overwrite != hdrOverwrite {
		return nil, fmt.Errorf("%w: overwrite %v != %v", ErrLayoutMismatch, opt.overwrite, hdrOverwrite)
	}
	opt.overwrite = hdrOverwrite

	hdrPadded := (meta.flags & ringFlagPaddedSlots) != 0
	if opt.paddedSet && opt.paddedSlots != hdrPadded {
		return nil, fmt.Errorf("%w: paddedSlots %v != %v", ErrLayoutMismatch, opt.paddedSlots, hdrPadded)
	}
	opt.paddedSlots = hdrPadded

	hdrAutoRec := (meta.flags & ringFlagAutoRecover) != 0
	if opt.autoRecSet && opt.autoRecover != hdrAutoRec {
		return nil, fmt.Errorf("%w: autoRecover %v != %v", ErrLayoutMismatch, opt.autoRecover, hdrAutoRec)
	}
	opt.autoRecover = hdrAutoRec

	if opt.maxWorkersSet && opt.recoveryCfg.MaxWorkers != meta.maxWorkers {
		return nil, fmt.Errorf("%w: MaxWorkers %d != %d", ErrLayoutMismatch, opt.recoveryCfg.MaxWorkers, meta.maxWorkers)
	}
	opt.recoveryCfg.MaxWorkers = meta.maxWorkers

	return openRingWithOptions[T](meta.capacity, opt)
}

func openRingWithOptions[T any](capacity uint64, opt *ringOptions) (*Ring[T], error) {
	spec, slotValOff, err := computeTypedRingSpec[T](capacity, opt)
	if err != nil {
		return nil, err
	}
	r := &Ring[T]{
		elemSize:   spec.elemSize,
		slotValOff: slotValOff,
	}
	fixed := opt.mode == ModeMPMC || opt.overwrite
	r.initCore(opt, capacity, spec.slotStride, int(spec.elemSize), fixed)
	if err := r.open(opt.finder(opt.name), spec, opt, r.coldRepair); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Ring[T]) coldRepair(_ []workerEntry) uint64 {
	if r.fixedSlot {
		return r.coldRepairFixed()
	}
	return 0
}

// TryPush attempts to enqueue v without blocking.
func (r *Ring[T]) TryPush(v T) error {
	if r == nil || !r.enter(&r.prod) {
		return ErrClosed
	}
	var err error
	if r.mode == ModeSPSC && !r.overwrite {
		err = r.tryPushSPSCNormal(v)
	} else {
		err = r.tryPushSlow(v)
	}
	r.exit(&r.prod)
	return err
}

// TryPop attempts to dequeue an element without blocking.
func (r *Ring[T]) TryPop() (T, error) {
	var v T
	if r == nil || !r.enter(&r.cons) {
		return v, ErrClosed
	}
	var err error
	if r.mode == ModeSPSC && !r.overwrite {
		err = r.tryPopSPSCNormal(&v)
	} else {
		err = r.tryPopSlow(&v)
	}
	r.exit(&r.cons)
	return v, err
}

// Push enqueues v, backing off adaptively until space is available or ctx is cancelled.
func (r *Ring[T]) Push(ctx context.Context, v T) error {
	if r == nil || r.closed.Load() {
		return ErrClosed
	}
	bo := newBackoff(r.backoffCfg)
	defer bo.close()
	for {
		err := r.TryPush(v)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrFull) && !errors.Is(err, ErrSlotPinned) {
			return err
		}
		if err := bo.wait(ctx); err != nil {
			return err
		}
	}
}

// Pop dequeues an element, backing off adaptively until an item arrives or ctx is cancelled.
func (r *Ring[T]) Pop(ctx context.Context) (T, error) {
	var zero T
	if r == nil || r.closed.Load() {
		return zero, ErrClosed
	}
	bo := newBackoff(r.backoffCfg)
	defer bo.close()
	for {
		v, err := r.TryPop()
		if err == nil {
			return v, nil
		}
		if !errors.Is(err, ErrEmpty) {
			return zero, err
		}
		if err := bo.wait(ctx); err != nil {
			return zero, err
		}
	}
}

// TryPushBatch enqueues as many elements from items as currently fit, returning the count written.
func (r *Ring[T]) TryPushBatch(items []T) (int, error) {
	if r == nil || !r.enter(&r.prod) {
		return 0, ErrClosed
	}
	defer r.exit(&r.prod)
	if len(items) == 0 {
		return 0, nil
	}
	switch {
	case r.mode == ModeMPMC:
		return r.tryPushBatchMPMC(items)
	case r.overwrite:
		return r.tryPushBatchOW(items)
	default:
		return r.tryPushBatchSPSCNormal(items)
	}
}

// TryPopBatch dequeues up to len(dst) elements into dst, returning the count read.
func (r *Ring[T]) TryPopBatch(dst []T) (int, error) {
	if r == nil || !r.enter(&r.cons) {
		return 0, ErrClosed
	}
	defer r.exit(&r.cons)
	if len(dst) == 0 {
		return 0, nil
	}
	switch {
	case r.mode == ModeMPMC:
		return r.tryPopBatchMPMC(dst)
	case r.overwrite:
		return r.tryPopBatchOW(dst)
	default:
		return r.tryPopBatchSPSCNormal(dst)
	}
}

// TryReserve reserves a slot for zero-copy writing without blocking.
func (r *Ring[T]) TryReserve() (WriteSlot[T], error) {
	if r == nil || !r.enter(&r.prod) {
		return WriteSlot[T]{}, ErrClosed
	}
	var ws WriteSlot[T]
	var err error
	if r.mode == ModeSPSC && !r.overwrite {
		ws, err = r.tryReserveSPSCNormal()
	} else {
		ws, err = r.tryReserveSlow()
	}
	r.exit(&r.prod)
	return ws, err
}

// Reserve reserves a slot for zero-copy writing, blocking until space is available or ctx is cancelled.
func (r *Ring[T]) Reserve(ctx context.Context) (WriteSlot[T], error) {
	if r == nil || r.closed.Load() {
		return WriteSlot[T]{}, ErrClosed
	}
	bo := newBackoff(r.backoffCfg)
	defer bo.close()
	for {
		s, err := r.TryReserve()
		if err == nil {
			return s, nil
		}
		if !errors.Is(err, ErrFull) && !errors.Is(err, ErrSlotPinned) {
			return WriteSlot[T]{}, err
		}
		if err := bo.wait(ctx); err != nil {
			return WriteSlot[T]{}, err
		}
	}
}

// TryPeek pins the next readable slot for zero-copy reading without blocking.
func (r *Ring[T]) TryPeek() (ReadSlot[T], error) {
	if r == nil || !r.enter(&r.cons) {
		return ReadSlot[T]{}, ErrClosed
	}
	var rs ReadSlot[T]
	var err error
	if r.mode == ModeSPSC && !r.overwrite {
		rs, err = r.tryPeekSPSCNormal()
	} else {
		rs, err = r.tryPeekSlow()
	}
	r.exit(&r.cons)
	return rs, err
}

// Peek pins the next readable slot for zero-copy reading, blocking until available or ctx is cancelled.
func (r *Ring[T]) Peek(ctx context.Context) (ReadSlot[T], error) {
	if r == nil || r.closed.Load() {
		return ReadSlot[T]{}, ErrClosed
	}
	bo := newBackoff(r.backoffCfg)
	defer bo.close()
	for {
		s, err := r.TryPeek()
		if err == nil {
			return s, nil
		}
		if !errors.Is(err, ErrEmpty) {
			return ReadSlot[T]{}, err
		}
		if err := bo.wait(ctx); err != nil {
			return ReadSlot[T]{}, err
		}
	}
}

// Recover explicitly scans for slots and roles stranded by dead workers and repairs them.
// It returns the number of repaired slots.
func (r *Ring[T]) Recover() (int, error) {
	if r == nil {
		return 0, ErrClosed
	}
	return r.recoverNow(nil)
}

// Stats returns a point-in-time snapshot of queue metrics (no system calls).
// It is safe to call on a nil or closed Ring (only static fields are filled in then).
func (r *Ring[T]) Stats() RingStats {
	if r == nil {
		return RingStats{}
	}
	return r.stats()
}

// ActiveWorkers returns the number of live handles attached to the ring (probes kernel locks).
// It returns 0 when crash recovery is disabled.
func (r *Ring[T]) ActiveWorkers() (int, error) {
	if r == nil {
		return 0, ErrClosed
	}
	return r.activeWorkers()
}

// Reset discards all queued elements and clears the Dropped/Recovered counters and data slots,
// preserving the shared header and WorkerTable. Cursors stay monotonic (Head is moved to Tail),
// so other attached handles remain valid. It must not race with in-flight producers/consumers,
// and fails with ErrAlreadyReserved/ErrAlreadyPinned while this handle holds a slot.
func (r *Ring[T]) Reset() error {
	if r == nil {
		return ErrClosed
	}
	return r.resetDrain()
}

// Flush synchronously persists dirty pages to the backing file.
func (r *Ring[T]) Flush() error {
	if r == nil {
		return ErrClosed
	}
	return r.flush()
}

// Close releases this handle's roles, unregisters its kernel liveness lock and unmaps the shared
// memory (idempotent). If operations are still in flight on other goroutines, unmapping is deferred
// until the last one returns; those and all later operations fail with ErrClosed.
func (r *Ring[T]) Close() error {
	if r == nil {
		return nil
	}
	return r.close()
}

// Unlink removes the backing shared memory file.
func (r *Ring[T]) Unlink() error {
	if r == nil || r.region == nil {
		return ErrClosed
	}
	return r.region.Unlink()
}

// Path returns the backing file path.
func (r *Ring[T]) Path() string {
	if r == nil || r.region == nil {
		return ""
	}
	return r.region.Path()
}

// Created reports whether this call created or force-rebuilt the ring.
func (r *Ring[T]) Created() bool {
	if r == nil || r.region == nil {
		return false
	}
	return r.region.Created()
}

func (r *Ring[T]) valPtr(base unsafe.Pointer) *T {
	return (*T)(unsafe.Add(base, int(r.slotValOff)))
}

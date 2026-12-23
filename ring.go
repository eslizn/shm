package shm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"unsafe"
)

const (
	ringMinCapacity uint64 = 2
)

// Ring is a cross-process, lock-free, fixed-capacity generic ring queue backed by shared memory.
// T must be a non-zero-sized POD type containing no pointers or reference types.
type Ring[T any] struct {
	region   *Region
	hdr      *ringHeader
	worker   *workerHandle
	dataBase unsafe.Pointer
	dataLen  uint64

	mode        RingMode
	overwrite   bool
	paddedSlots bool
	autoRecover bool
	recoveryCfg RecoveryConfig
	backoffCfg  BackoffConfig

	cap        uint64
	mask       uint64
	elemSize   uint64
	elemAlign  uint64
	slotValOff uint64
	slotStride uint64

	// SPSC local cursor caches (only touched by the owning producer/consumer).
	cachedHead uint64
	cachedTail uint64
	reserved   bool
	pinned     bool

	// Cold-path stall trackers (separate for producer and consumer).
	prodRecovery recoveryTracker
	consRecovery recoveryTracker

	closed atomic.Bool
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
func (s *WriteSlot[T]) Commit() {
	if s == nil || s.ring == nil {
		return
	}
	r := s.ring
	pos := s.pos
	s.ring = nil
	s.ptr = nil
	if r.closed.Load() {
		return
	}
	if r.mode == ModeSPSC && !r.overwrite {
		r.reserved = false
		r.hdr.Tail.Store(pos + 1)
		return
	}
	if r.mode == ModeSPSC {
		r.reserved = false
	}
	commitRingSlotSlow(r.hdr, r.dataBase, r.slotStride, r.mask, r.mode, r.autoRecover, pos)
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
	if r.closed.Load() {
		return
	}
	if r.mode == ModeSPSC && !r.overwrite {
		r.reserved = false
		return
	}
	if r.mode == ModeSPSC {
		r.reserved = false
	}
	cancelRingSlotSlow(r.dataBase, r.slotStride, r.mask, r.mode, r.autoRecover, pos)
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
	if r.closed.Load() {
		return
	}
	if r.mode == ModeSPSC && !r.overwrite {
		r.pinned = false
		r.hdr.Head.Store(pos + 1)
		return
	}
	if r.mode == ModeSPSC {
		r.pinned = false
	}
	releaseRingSlotSlow(r.hdr, r.dataBase, r.slotStride, r.mask, r.cap, r.mode, r.autoRecover, pos)
}

func computeTypedRingSpec[T any](capacity uint64, opt *ringOptions) (ringSpec, uint64, error) {
	if !isPowerOfTwo(capacity) || capacity < ringMinCapacity {
		return ringSpec{}, 0, fmt.Errorf("%w: capacity %d must be a power of 2 >= %d", ErrInvalidSize, capacity, ringMinCapacity)
	}
	if opt.mode == ModeMPSC {
		return ringSpec{}, 0, fmt.Errorf("%w: Ring[T] supports ModeSPSC and ModeMPMC (use ByteRing for ModeMPSC)", ErrInvalidSize)
	}
	if opt.mode != ModeSPSC && opt.mode != ModeMPMC {
		return ringSpec{}, 0, fmt.Errorf("%w: invalid ring mode %s", ErrInvalidSize, opt.mode)
	}
	if opt.overwrite && opt.mode != ModeSPSC {
		return ringSpec{}, 0, fmt.Errorf("%w: WithOverwrite is only supported in ModeSPSC", ErrInvalidSize)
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
	path := opt.finder(opt.name)

	r := &Ring[T]{
		mode:         opt.mode,
		overwrite:    opt.overwrite,
		paddedSlots:  opt.paddedSlots,
		autoRecover:  opt.autoRecover,
		recoveryCfg:  opt.recoveryCfg,
		backoffCfg:   opt.backoffCfg,
		cap:          capacity,
		mask:         capacity - 1,
		elemSize:     spec.elemSize,
		elemAlign:    spec.elemAlign,
		slotValOff:   slotValOff,
		slotStride:   spec.slotStride,
		dataLen:      capacity * spec.slotStride,
		prodRecovery: newRecoveryTracker(opt.autoRecover, opt.recoveryCfg),
		consRecovery: newRecoveryTracker(opt.autoRecover, opt.recoveryCfg),
	}

	reg, err := openRegionWithInit(path, int64(spec.totalSize), &opt.regionOptions, opt.autoRecover, func(data []byte, created *bool, lk fileLock) error {
		needInit := *created
		if !needInit {
			hdr, vErr := validateHeaderIntegrity(data, int64(spec.totalSize), spec.magic)
			if vErr == nil {
				vErr = validateHeaderMatch(hdr, spec)
			}
			if vErr != nil {
				if !opt.force {
					return vErr
				}
				needInit = true
				*created = true
			}
		}

		hdr := headerAt(data)
		r.hdr = hdr
		r.dataBase = unsafe.Add(unsafe.Pointer(&data[0]), int(spec.dataOffset))

		if needInit {
			clear(data)
			writeHeaderMeta(data, spec)
			r.initSlots()
			hdr.State.Store(ringStateReady)
		}

		var coldRepair func() uint64
		if !needInit && opt.autoRecover {
			coldRepair = r.coldRepair
		}
		wh, err := registerWorker(hdr, data, lk, spec.maxWorkers, opt.autoRecover, coldRepair)
		if err != nil {
			return err
		}
		r.worker = wh
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.region = reg
	return r, nil
}

func (r *Ring[T]) initSlots() {
	if r.mode == ModeSPSC && !r.overwrite {
		return
	}
	for i := uint64(0); i < r.cap; i++ {
		base := unsafe.Add(r.dataBase, int(i*r.slotStride))
		if r.mode == ModeMPMC {
			atomic.StoreUint64(slotSeqPtr(base), 2*i)
		} else {
			atomic.StoreUint64(slotSeqPtr(base), i*4+slotStateFree)
		}
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
}

func (r *Ring[T]) coldRepair() uint64 {
	if r.mode == ModeMPMC {
		return r.coldRepairMPMC()
	}
	if r.overwrite {
		return r.coldRepairSPSCOverwrite()
	}
	return 0
}

// TryPush attempts to enqueue v without blocking.
func (r *Ring[T]) TryPush(v T) error {
	if r == nil || r.closed.Load() {
		return ErrClosed
	}
	if r.mode == ModeMPMC {
		return r.tryPushMPMC(v)
	}
	if r.overwrite {
		return r.tryPushSPSCOverwrite(v)
	}
	return r.tryPushSPSCNormal(v)
}

// TryPop attempts to dequeue an element without blocking.
func (r *Ring[T]) TryPop() (T, error) {
	var zero T
	if r == nil || r.closed.Load() {
		return zero, ErrClosed
	}
	if r.mode == ModeMPMC {
		return r.tryPopMPMC()
	}
	if r.overwrite {
		return r.tryPopSPSCOverwrite()
	}
	return r.tryPopSPSCNormal()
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
			bo.reset()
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
	if r == nil || r.closed.Load() {
		var zero T
		return zero, ErrClosed
	}
	bo := newBackoff(r.backoffCfg)
	defer bo.close()
	for {
		v, err := r.TryPop()
		if err == nil {
			bo.reset()
			return v, nil
		}
		if !errors.Is(err, ErrEmpty) {
			var zero T
			return zero, err
		}
		if err := bo.wait(ctx); err != nil {
			var zero T
			return zero, err
		}
	}
}

// TryPushBatch enqueues as many elements from items as currently fit, returning the count written.
func (r *Ring[T]) TryPushBatch(items []T) (int, error) {
	if r == nil || r.closed.Load() {
		return 0, ErrClosed
	}
	if len(items) == 0 {
		return 0, nil
	}
	if r.mode == ModeMPMC {
		return r.tryPushBatchMPMC(items)
	}
	if r.overwrite {
		return r.tryPushBatchSPSCOverwrite(items)
	}
	return r.tryPushBatchSPSCNormal(items)
}

// TryPopBatch dequeues up to len(dst) elements into dst, returning the count read.
func (r *Ring[T]) TryPopBatch(dst []T) (int, error) {
	if r == nil || r.closed.Load() {
		return 0, ErrClosed
	}
	if len(dst) == 0 {
		return 0, nil
	}
	if r.mode == ModeMPMC {
		return r.tryPopBatchMPMC(dst)
	}
	if r.overwrite {
		return r.tryPopBatchSPSCOverwrite(dst)
	}
	return r.tryPopBatchSPSCNormal(dst)
}

// TryReserve reserves a slot for zero-copy writing without blocking.
func (r *Ring[T]) TryReserve() (WriteSlot[T], error) {
	if r == nil || r.closed.Load() {
		return WriteSlot[T]{}, ErrClosed
	}
	if r.mode == ModeSPSC && !r.overwrite {
		return r.tryReserveSPSCNormal()
	}
	return r.tryReserveSlow()
}

//go:noinline
func (r *Ring[T]) tryReserveSlow() (WriteSlot[T], error) {
	if r.mode == ModeMPMC {
		return r.tryReserveMPMC()
	}
	return r.tryReserveSPSCOverwrite()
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
			bo.reset()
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
	if r == nil || r.closed.Load() {
		return ReadSlot[T]{}, ErrClosed
	}
	if r.mode == ModeSPSC && !r.overwrite {
		return r.tryPeekSPSCNormal()
	}
	return r.tryPeekSlow()
}

//go:noinline
func (r *Ring[T]) tryPeekSlow() (ReadSlot[T], error) {
	if r.mode == ModeMPMC {
		return r.tryPeekMPMC()
	}
	return r.tryPeekSPSCOverwrite()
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
			bo.reset()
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

//go:noinline
func commitRingSlotSlow(hdr *ringHeader, dataBase unsafe.Pointer, slotStride, mask uint64, mode RingMode, autoRecover bool, pos uint64) {
	base := unsafe.Add(dataBase, int((pos&mask)*slotStride))
	if autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	if mode == ModeMPMC {
		atomic.StoreUint64(slotSeqPtr(base), 2*pos+1)
		return
	}
	atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateReady)
	hdr.Tail.Store(pos + 1)
}

//go:noinline
func cancelRingSlotSlow(dataBase unsafe.Pointer, slotStride, mask uint64, mode RingMode, autoRecover bool, pos uint64) {
	base := unsafe.Add(dataBase, int((pos&mask)*slotStride))
	if autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	if mode == ModeMPMC {
		atomic.StoreUint64(slotSeqPtr(base), 2*pos+2)
		return
	}
	atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateFree)
}

//go:noinline
func releaseRingSlotSlow(hdr *ringHeader, dataBase unsafe.Pointer, slotStride, mask, capVal uint64, mode RingMode, autoRecover bool, pos uint64) {
	base := unsafe.Add(dataBase, int((pos&mask)*slotStride))
	if mode == ModeMPMC {
		if autoRecover {
			atomic.StoreUint64(slotOwnerPtr(base), 0)
		}
		atomic.StoreUint64(slotSeqPtr(base), 2*(pos+capVal))
		return
	}
	hdr.Head.CompareAndSwap(pos, pos+1)
	if autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), (pos+capVal)*4+slotStateFree)
}

// Recover explicitly scans for slots stranded by dead workers and repairs them lock-free.
func (r *Ring[T]) Recover() (int, error) {
	if r == nil || r.closed.Load() {
		return 0, ErrClosed
	}
	if !r.autoRecover || r.worker == nil {
		return 0, nil
	}
	var n uint64
	if r.mode == ModeMPMC {
		n = r.recoverOnlineMPMC()
	} else if r.overwrite {
		n = r.recoverOnlineSPSCOverwrite()
	}
	r.worker.clearDeadWorkerTokens()
	return int(n), nil
}

// Stats returns a point-in-time snapshot of queue metrics.
func (r *Ring[T]) Stats() RingStats {
	if r == nil || r.closed.Load() {
		return RingStats{Mode: r.mode, Overwrite: r.overwrite}
	}
	h := r.hdr.Head.Load()
	t := r.hdr.Tail.Load()
	var length uint64
	if t > h {
		length = t - h
		if length > r.cap {
			length = r.cap
		}
	}
	return RingStats{
		Len:            length,
		Cap:            r.cap,
		Head:           h,
		Tail:           t,
		Dropped:        r.hdr.Dropped.Load(),
		Recovered:      r.hdr.Recovered.Load(),
		ActiveWorkers:  r.worker.activeWorkers(),
		Mode:           r.mode,
		Overwrite:      r.overwrite,
		MaxMessageSize: int(r.elemSize),
	}
}

// Reset clears queue cursors, counters, and data slots while preserving the shared header and WorkerTable.
// Must only be called when no concurrent producers or consumers are active.
func (r *Ring[T]) Reset() error {
	if r == nil || r.closed.Load() {
		return ErrClosed
	}
	r.hdr.Head.Store(0)
	r.hdr.Tail.Store(0)
	r.hdr.Dropped.Store(0)
	r.hdr.Recovered.Store(0)
	r.cachedHead = 0
	r.cachedTail = 0
	r.reserved = false
	r.pinned = false
	r.prodRecovery.reset()
	r.consRecovery.reset()
	clear(unsafe.Slice((*byte)(r.dataBase), int(r.dataLen)))
	r.initSlots()
	return nil
}

// Flush synchronously persists dirty pages to the backing file.
func (r *Ring[T]) Flush() error {
	if r == nil || r.closed.Load() {
		return ErrClosed
	}
	return r.region.Flush()
}

// Close unregisters this worker's kernel liveness lock and unmaps the shared memory (idempotent).
func (r *Ring[T]) Close() error {
	if r == nil {
		return nil
	}
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	r.worker.unregister()
	return r.region.Close()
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

package shm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"unsafe"
)

const (
	byteRingMinSPSCBytes uint64 = 64
	byteRingMinMPSCBytes uint64 = 128

	byteSlotLenOff     = 16
	byteSlotFlagsOff   = 20
	byteSlotPayloadOff = 24
)

// ByteRing is a cross-process, lock-free byte-message ring queue backed by shared memory.
// NewByteRing takes total data bufferBytes so switching ModeSPSC, ModeMPSC, and ModeMPMC
// only requires changing WithMode.
type ByteRing struct {
	region   *Region
	hdr      *ringHeader
	worker   *workerHandle
	dataBase unsafe.Pointer
	dataBuf  []byte
	dataLen  uint64

	mode        RingMode
	overwrite   bool
	paddedSlots bool
	fixedSlot   bool
	autoRecover bool
	recoveryCfg RecoveryConfig
	backoffCfg  BackoffConfig

	// Variable-length modes (SPSC normal, MPSC): cap is bufferBytes, mask = cap - 1.
	// Fixed-slot modes (SPSC+Overwrite, MPMC): cap is slotCount, mask = cap - 1.
	cap        uint64
	mask       uint64
	maxMsgSize int
	slotStride uint64

	// SPSC local caches & re-entrancy guards.
	cachedHead uint64
	cachedTail uint64
	reserved   bool
	pinned     bool

	prodRecovery recoveryTracker
	consRecovery recoveryTracker

	closed atomic.Bool
}

// WriteReservation represents a zero-copy contiguous write buffer inside a ByteRing.
// WriteReservation is a value handle (zero heap allocations); do not copy it after creation
// (pass *WriteReservation if forwarding to a helper function).
type WriteReservation struct {
	ring *ByteRing
	buf  []byte
	pos  uint64 // SPSC normal: frameStartPos; SPSC overwrite/MPMC: slot pos; MPSC: frameOff
}

// Valid reports whether the reservation is still active (not committed, cancelled, or closed).
func (w *WriteReservation) Valid() bool {
	return w != nil && w.ring != nil && !w.ring.closed.Load()
}

// Bytes returns the contiguous writable payload slice, or nil if finished or closed.
func (w *WriteReservation) Bytes() []byte {
	if w == nil || w.ring == nil || w.ring.closed.Load() {
		return nil
	}
	return w.buf
}

// Commit publishes all reserved bytes in this reservation (idempotent).
func (w *WriteReservation) Commit() error {
	if w == nil || w.ring == nil {
		return nil
	}
	b := w.ring
	pos := w.pos
	n := len(w.buf)
	w.ring = nil
	w.buf = nil
	if b.closed.Load() {
		return ErrClosed
	}
	b.commitReservation(pos, n, n)
	return nil
}

// CommitLen publishes the first n bytes (0 <= n <= len(Bytes())) of this reservation.
// If n is out of range, ErrInvalidSize is returned and the reservation remains valid.
func (w *WriteReservation) CommitLen(n int) error {
	if w == nil || w.ring == nil {
		return nil
	}
	reserved := len(w.buf)
	if n < 0 || n > reserved {
		return errCommitLenOutOfRange(n, reserved)
	}
	b := w.ring
	pos := w.pos
	w.ring = nil
	w.buf = nil
	if b.closed.Load() {
		return ErrClosed
	}
	b.commitReservation(pos, reserved, n)
	return nil
}

// Cancel aborts the reservation without publishing a message (idempotent).
func (w *WriteReservation) Cancel() {
	if w == nil || w.ring == nil {
		return
	}
	b := w.ring
	pos := w.pos
	reserved := len(w.buf)
	w.ring = nil
	w.buf = nil
	if b.closed.Load() {
		return
	}
	b.cancelReservation(pos, reserved)
}

// ReadView represents a zero-copy pinned contiguous message inside a ByteRing.
// ReadView is a value handle (zero heap allocations); do not copy it after creation
// (pass *ReadView if forwarding to a helper function).
type ReadView struct {
	ring *ByteRing
	buf  []byte
	pos  uint64 // SPSC normal/MPSC: nextHead; SPSC overwrite/MPMC: slot pos
}

// Valid reports whether the view is still active (not released or closed).
func (r *ReadView) Valid() bool {
	return r != nil && r.ring != nil && !r.ring.closed.Load()
}

// Bytes returns the contiguous read-only message slice, or nil if released or closed.
func (r *ReadView) Bytes() []byte {
	if r == nil || r.ring == nil || r.ring.closed.Load() {
		return nil
	}
	return r.buf
}

// Release releases the pinned message and advances/recycles space (idempotent).
func (r *ReadView) Release() {
	if r == nil || r.ring == nil {
		return
	}
	b := r.ring
	pos := r.pos
	r.ring = nil
	r.buf = nil
	if b.closed.Load() {
		return
	}
	b.releaseView(pos)
}

//go:noinline
func errCommitLenOutOfRange(n, max int) error {
	return fmt.Errorf("%w: commit length %d out of range [0, %d]", ErrInvalidSize, n, max)
}

//go:noinline
func errNegativeReserveSize(size int) error {
	return fmt.Errorf("%w: negative reserve size %d", ErrInvalidSize, size)
}

//go:noinline
func errMessageTooLarge(n, max int) error {
	return fmt.Errorf("%w: %d > max %d", ErrMessageTooLarge, n, max)
}

func floorPowerOfTwo(v uint64) uint64 {
	if v == 0 {
		return 0
	}
	p := uint64(1)
	for (p << 1) != 0 && (p << 1) <= v {
		p <<= 1
	}
	return p
}

func computeByteRingSpec(bufferBytes uint64, opt *ringOptions) (ringSpec, bool, error) {
	if opt.mode != ModeSPSC && opt.mode != ModeMPSC && opt.mode != ModeMPMC {
		return ringSpec{}, false, fmt.Errorf("%w: invalid ring mode %s", ErrInvalidSize, opt.mode)
	}
	if opt.overwrite && opt.mode != ModeSPSC {
		return ringSpec{}, false, fmt.Errorf("%w: WithOverwrite is only supported in ModeSPSC", ErrInvalidSize)
	}

	fixedSlot := opt.mode == ModeMPMC || (opt.mode == ModeSPSC && opt.overwrite)
	var flags uint32
	if opt.overwrite {
		flags |= ringFlagOverwrite
	}
	if opt.paddedSlots {
		flags |= ringFlagPaddedSlots
	}
	if fixedSlot {
		flags |= ringFlagFixedSlot
	}
	if opt.autoRecover {
		flags |= ringFlagAutoRecover
	}

	dataOff := calcDataOffset(opt.recoveryCfg.MaxWorkers)

	if fixedSlot {
		maxMsg := opt.maxMsgSize
		if !opt.maxMsgSizeSet {
			maxMsg = defaultMaxMessageSize
		}
		if maxMsg <= 0 {
			return ringSpec{}, false, fmt.Errorf("%w: maxMessageSize %d must be > 0", ErrInvalidSize, maxMsg)
		}
		var slotCount uint64
		if opt.slotCountSet {
			if !isPowerOfTwo(opt.slotCount) || opt.slotCount < 2 {
				return ringSpec{}, false, fmt.Errorf("%w: slotCount %d must be a power of 2 >= 2", ErrInvalidSize, opt.slotCount)
			}
			slotCount = opt.slotCount
		} else {
			if bufferBytes == 0 {
				return ringSpec{}, false, fmt.Errorf("%w: bufferBytes must be > 0", ErrInvalidSize)
			}
			slotCount = floorPowerOfTwo(bufferBytes / uint64(maxMsg))
			if slotCount < 2 {
				return ringSpec{}, false, fmt.Errorf("%w: bufferBytes %d too small for maxMessageSize %d (need at least 2 slots)", ErrInvalidSize, bufferBytes, maxMsg)
			}
		}

		strideAlign := uint64(8)
		if opt.paddedSlots {
			strideAlign = cacheLineSize
		}
		slotStride := alignUp(uint64(byteSlotPayloadOff)+uint64(maxMsg), strideAlign)
		dataLen := slotCount * slotStride
		if slotCount != 0 && dataLen/slotCount != slotStride {
			return ringSpec{}, false, fmt.Errorf("%w: ByteRing data size overflow", ErrInvalidSize)
		}
		totalSize := dataOff + dataLen
		if totalSize < dataOff {
			return ringSpec{}, false, fmt.Errorf("%w: ByteRing total size overflow", ErrInvalidSize)
		}
		return ringSpec{
			magic:      magicByteRing,
			kind:       ringKindByte,
			mode:       opt.mode,
			flags:      flags,
			maxWorkers: opt.recoveryCfg.MaxWorkers,
			capacity:   bufferBytes,
			slotCount:  slotCount,
			elemSize:   uint64(maxMsg),
			elemAlign:  8,
			slotStride: slotStride,
			dataOffset: dataOff,
			totalSize:  totalSize,
		}, true, nil
	}

	// Variable-length modes (SPSC normal / MPSC).
	if opt.slotCountSet {
		return ringSpec{}, false, fmt.Errorf("%w: WithSlotCount is only valid in fixed-slot ByteRing modes (ModeMPMC or ModeSPSC+Overwrite)", ErrInvalidSize)
	}

	var minBytes, hdrSize uint64
	if opt.mode == ModeSPSC {
		minBytes = byteRingMinSPSCBytes
		hdrSize = spscFrameHdrSize
	} else {
		minBytes = byteRingMinMPSCBytes
		hdrSize = mpscFrameHdrSize
	}
	if !isPowerOfTwo(bufferBytes) || bufferBytes < minBytes {
		return ringSpec{}, false, fmt.Errorf("%w: bufferBytes %d must be a power of 2 >= %d for %s", ErrInvalidSize, bufferBytes, minBytes, opt.mode)
	}

	maxAllowed := bufferBytes/2 - hdrSize
	if opt.mode == ModeMPSC && maxAllowed > mpscMaxFrameSize-hdrSize {
		maxAllowed = mpscMaxFrameSize - hdrSize
	}
	maxMsg := int(maxAllowed)
	if opt.maxMsgSizeSet {
		if opt.maxMsgSize <= 0 || uint64(opt.maxMsgSize) > maxAllowed {
			return ringSpec{}, false, fmt.Errorf("%w: maxMessageSize %d out of range [1, %d]", ErrInvalidSize, opt.maxMsgSize, maxAllowed)
		}
		maxMsg = opt.maxMsgSize
	}

	totalSize := dataOff + bufferBytes
	if totalSize < dataOff {
		return ringSpec{}, false, fmt.Errorf("%w: ByteRing total size overflow", ErrInvalidSize)
	}

	return ringSpec{
		magic:      magicByteRing,
		kind:       ringKindByte,
		mode:       opt.mode,
		flags:      flags,
		maxWorkers: opt.recoveryCfg.MaxWorkers,
		capacity:   bufferBytes,
		slotCount:  0,
		elemSize:   uint64(maxMsg),
		elemAlign:  hdrSize,
		slotStride: 0,
		dataOffset: dataOff,
		totalSize:  totalSize,
	}, false, nil
}

// NewByteRing creates or opens a shared-memory lock-free ByteRing with the given total bufferBytes.
// Pass bufferBytes=0 with WithOpenOnly(true) (or use AttachByteRing) to auto-discover settings.
func NewByteRing(bufferBytes uint64, opts ...RingOption) (*ByteRing, error) {
	opt, err := collectRingOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := opt.validate(""); err != nil {
		return nil, err
	}
	if bufferBytes == 0 && opt.openOnly {
		return attachByteRingWithOptions(opt)
	}
	return openByteRingWithOptions(bufferBytes, opt)
}

// AttachByteRing attaches to an existing ByteRing and auto-discovers mode, capacity, and flags.
// Any explicitly passed option that conflicts with the header returns ErrLayoutMismatch.
func AttachByteRing(opts ...RingOption) (*ByteRing, error) {
	opt, err := collectRingOptions(opts)
	if err != nil {
		return nil, err
	}
	opt.openOnly = true
	if err := opt.validate(""); err != nil {
		return nil, err
	}
	return attachByteRingWithOptions(opt)
}

func attachByteRingWithOptions(opt *ringOptions) (*ByteRing, error) {
	path := opt.finder(opt.name)
	meta, err := sniffRingHeader(path, magicByteRing)
	if err != nil {
		return nil, err
	}
	if meta.kind != ringKindByte {
		return nil, fmt.Errorf("%w: expected ByteRing, got kind %d", ErrLayoutMismatch, meta.kind)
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

	if opt.maxMsgSizeSet && uint64(opt.maxMsgSize) != meta.elemSize {
		return nil, fmt.Errorf("%w: maxMessageSize %d != %d", ErrLayoutMismatch, opt.maxMsgSize, meta.elemSize)
	}
	opt.maxMsgSize = int(meta.elemSize)
	opt.maxMsgSizeSet = true

	if (meta.flags & ringFlagFixedSlot) != 0 {
		if opt.slotCountSet && opt.slotCount != meta.slotCount {
			return nil, fmt.Errorf("%w: slotCount %d != %d", ErrLayoutMismatch, opt.slotCount, meta.slotCount)
		}
		opt.slotCount = meta.slotCount
		opt.slotCountSet = true
	}

	return openByteRingWithOptions(meta.capacity, opt)
}

func openByteRingWithOptions(bufferBytes uint64, opt *ringOptions) (*ByteRing, error) {
	spec, fixedSlot, err := computeByteRingSpec(bufferBytes, opt)
	if err != nil {
		return nil, err
	}
	path := opt.finder(opt.name)

	capVal := spec.capacity
	if fixedSlot {
		capVal = spec.slotCount
	}
	dataLen := spec.totalSize - spec.dataOffset

	b := &ByteRing{
		mode:         opt.mode,
		overwrite:    opt.overwrite,
		paddedSlots:  opt.paddedSlots,
		fixedSlot:    fixedSlot,
		autoRecover:  opt.autoRecover,
		recoveryCfg:  opt.recoveryCfg,
		backoffCfg:   opt.backoffCfg,
		cap:          capVal,
		mask:         capVal - 1,
		maxMsgSize:   int(spec.elemSize),
		slotStride:   spec.slotStride,
		dataLen:      dataLen,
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
		b.hdr = hdr
		b.dataBuf = data[spec.dataOffset:]
		b.dataBase = unsafe.Pointer(&b.dataBuf[0])

		if needInit {
			clear(data)
			writeHeaderMeta(data, spec)
			b.initSlots()
			hdr.State.Store(ringStateReady)
		}

		var coldRepair func() uint64
		if !needInit && opt.autoRecover {
			coldRepair = b.coldRepair
		}
		wh, err := registerWorker(hdr, data, lk, spec.maxWorkers, opt.autoRecover, coldRepair)
		if err != nil {
			return err
		}
		b.worker = wh
		return nil
	})
	if err != nil {
		return nil, err
	}
	b.region = reg
	return b, nil
}

func (b *ByteRing) initSlots() {
	if !b.fixedSlot {
		return
	}
	for i := uint64(0); i < b.cap; i++ {
		base := unsafe.Add(b.dataBase, int(i*b.slotStride))
		if b.mode == ModeMPMC {
			atomic.StoreUint64(slotSeqPtr(base), 2*i)
		} else {
			atomic.StoreUint64(slotSeqPtr(base), i*4+slotStateFree)
		}
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
}

func (b *ByteRing) coldRepair() uint64 {
	if b.mode == ModeMPMC {
		return b.coldRepairMPMC()
	}
	if b.mode == ModeMPSC {
		return b.coldRepairMPSC()
	}
	if b.overwrite {
		return b.coldRepairSPSCOverwrite()
	}
	return 0
}

// MaxMessageSize returns the maximum payload length in bytes allowed for a single message.
func (b *ByteRing) MaxMessageSize() int {
	if b == nil {
		return 0
	}
	return b.maxMsgSize
}

// TryPush writes msg into the ring without blocking. Supports 0-byte empty messages.
func (b *ByteRing) TryPush(msg []byte) error {
	if b == nil || b.closed.Load() {
		return ErrClosed
	}
	if len(msg) > b.maxMsgSize {
		return errMessageTooLarge(len(msg), b.maxMsgSize)
	}
	if b.mode == ModeMPMC {
		return b.tryPushMPMC(msg)
	}
	if b.mode == ModeMPSC {
		return b.tryPushMPSC(msg)
	}
	if b.overwrite {
		return b.tryPushSPSCOverwrite(msg)
	}
	return b.tryPushSPSCNormal(msg)
}

// Push writes msg into the ring, backing off adaptively until space is available or ctx is cancelled.
func (b *ByteRing) Push(ctx context.Context, msg []byte) error {
	if b == nil || b.closed.Load() {
		return ErrClosed
	}
	bo := newBackoff(b.backoffCfg)
	defer bo.close()
	for {
		err := b.TryPush(msg)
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

// TryPushBatch writes as many messages from msgs as currently fit.
// Returns the count written and any non-ErrFull error (such as ErrMessageTooLarge on the first item).
func (b *ByteRing) TryPushBatch(msgs [][]byte) (int, error) {
	if b == nil || b.closed.Load() {
		return 0, ErrClosed
	}
	if len(msgs) == 0 {
		return 0, nil
	}
	if b.mode == ModeSPSC && !b.overwrite {
		return b.tryPushBatchSPSCNormal(msgs)
	}
	written := 0
	for i := range msgs {
		if err := b.TryPush(msgs[i]); err != nil {
			if errors.Is(err, ErrFull) || errors.Is(err, ErrSlotPinned) {
				return written, nil
			}
			return written, err
		}
		written++
	}
	return written, nil
}

// TryPop reads the next message into dst and returns dst[:n].
// If len(dst) is smaller than the message length, ErrBufferTooSmall is returned and the message is NOT consumed.
func (b *ByteRing) TryPop(dst []byte) ([]byte, error) {
	if b == nil || b.closed.Load() {
		return nil, ErrClosed
	}
	if b.mode == ModeMPMC {
		return b.tryPopMPMC(dst)
	}
	if b.mode == ModeMPSC {
		return b.tryPopMPSC(dst)
	}
	if b.overwrite {
		return b.tryPopSPSCOverwrite(dst)
	}
	return b.tryPopSPSCNormal(dst)
}

// Pop reads the next message into dst, blocking adaptively until available or ctx is cancelled.
func (b *ByteRing) Pop(ctx context.Context, dst []byte) ([]byte, error) {
	if b == nil || b.closed.Load() {
		return nil, ErrClosed
	}
	bo := newBackoff(b.backoffCfg)
	defer bo.close()
	for {
		out, err := b.TryPop(dst)
		if err == nil {
			bo.reset()
			return out, nil
		}
		if !errors.Is(err, ErrEmpty) {
			return nil, err
		}
		if err := bo.wait(ctx); err != nil {
			return nil, err
		}
	}
}

// TryPopAlloc reads the next message into a newly allocated byte slice.
func (b *ByteRing) TryPopAlloc() ([]byte, error) {
	v, err := b.TryPeek()
	if err != nil {
		return nil, err
	}
	src := v.Bytes()
	out := make([]byte, len(src))
	copy(out, src)
	v.Release()
	return out, nil
}

// PopAlloc reads the next message into a newly allocated byte slice, blocking until available or ctx is cancelled.
func (b *ByteRing) PopAlloc(ctx context.Context) ([]byte, error) {
	if b == nil || b.closed.Load() {
		return nil, ErrClosed
	}
	bo := newBackoff(b.backoffCfg)
	defer bo.close()
	for {
		out, err := b.TryPopAlloc()
		if err == nil {
			bo.reset()
			return out, nil
		}
		if !errors.Is(err, ErrEmpty) {
			return nil, err
		}
		if err := bo.wait(ctx); err != nil {
			return nil, err
		}
	}
}

// TryPopBatch reads up to maxCount messages into freshly allocated slices.
func (b *ByteRing) TryPopBatch(maxCount int) ([][]byte, error) {
	if b == nil || b.closed.Load() {
		return nil, ErrClosed
	}
	if maxCount <= 0 {
		return nil, nil
	}
	var out [][]byte
	for len(out) < maxCount {
		msg, err := b.TryPopAlloc()
		if err != nil {
			if errors.Is(err, ErrEmpty) {
				break
			}
			return out, err
		}
		out = append(out, msg)
	}
	return out, nil
}

// TryConsumeBatch invokes fn on up to maxCount messages directly in shared memory (zero heap allocation).
// Returning false from fn stops iteration after releasing the current message.
func (b *ByteRing) TryConsumeBatch(maxCount int, fn func(msg []byte) bool) (int, error) {
	if b == nil || b.closed.Load() {
		return 0, ErrClosed
	}
	if maxCount <= 0 || fn == nil {
		return 0, nil
	}
	if b.mode == ModeSPSC && !b.overwrite {
		return b.tryConsumeBatchSPSCNormal(maxCount, fn)
	}
	consumed := 0
	for consumed < maxCount {
		var keepGoing bool
		switch {
		case b.mode == ModeMPMC:
			h, idx, ok := b.claimReadMPMC()
			if !ok {
				return consumed, nil
			}
			base := b.slotBase(idx)
			n := int(atomic.LoadUint32(byteSlotLenPtr(base)))
			keepGoing = fn(byteSlotPayload(base, n))
			b.releaseReadMPMC(h, idx)
		case b.mode == ModeMPSC:
			if b.pinned {
				return consumed, ErrAlreadyPinned
			}
			nextHead, frameOff, frameSize, payload, ok := b.nextMPSCRead()
			if !ok {
				return consumed, nil
			}
			b.pinned = true
			keepGoing = fn(payload)
			b.releaseReadMPSC(nextHead, frameOff, frameSize)
		case b.overwrite:
			h, idx, err := b.claimReadSPSCOverwrite()
			if err != nil {
				if errors.Is(err, ErrEmpty) {
					return consumed, nil
				}
				return consumed, err
			}
			base := b.slotBase(idx)
			n := int(*byteSlotLenPtr(base))
			b.pinned = true
			keepGoing = fn(byteSlotPayload(base, n))
			b.releaseReadSPSCOverwrite(h, idx)
		}
		consumed++
		if !keepGoing {
			break
		}
	}
	return consumed, nil
}

// TryReserve reserves a contiguous payload slice of size bytes for zero-copy writing.
func (b *ByteRing) TryReserve(size int) (WriteReservation, error) {
	if b == nil || b.closed.Load() {
		return WriteReservation{}, ErrClosed
	}
	if size < 0 {
		return WriteReservation{}, errNegativeReserveSize(size)
	}
	if size > b.maxMsgSize {
		return WriteReservation{}, errMessageTooLarge(size, b.maxMsgSize)
	}
	if b.mode == ModeSPSC && !b.overwrite {
		return b.tryReserveSPSCNormal(size)
	}
	return b.tryReserveSlow(size)
}

//go:noinline
func (b *ByteRing) tryReserveSlow(size int) (WriteReservation, error) {
	if b.mode == ModeMPMC {
		return b.tryReserveMPMC(size)
	}
	if b.mode == ModeMPSC {
		return b.tryReserveMPSC(size)
	}
	return b.tryReserveSPSCOverwrite(size)
}

// Reserve reserves a contiguous payload slice of size bytes, blocking until available or ctx is cancelled.
func (b *ByteRing) Reserve(ctx context.Context, size int) (WriteReservation, error) {
	if b == nil || b.closed.Load() {
		return WriteReservation{}, ErrClosed
	}
	bo := newBackoff(b.backoffCfg)
	defer bo.close()
	for {
		w, err := b.TryReserve(size)
		if err == nil {
			bo.reset()
			return w, nil
		}
		if !errors.Is(err, ErrFull) && !errors.Is(err, ErrSlotPinned) {
			return WriteReservation{}, err
		}
		if err := bo.wait(ctx); err != nil {
			return WriteReservation{}, err
		}
	}
}

// TryPeek pins the next readable message for zero-copy reading without blocking.
func (b *ByteRing) TryPeek() (ReadView, error) {
	if b == nil || b.closed.Load() {
		return ReadView{}, ErrClosed
	}
	if b.mode == ModeSPSC && !b.overwrite {
		return b.tryPeekSPSCNormal()
	}
	return b.tryPeekSlow()
}

//go:noinline
func (b *ByteRing) tryPeekSlow() (ReadView, error) {
	if b.mode == ModeMPMC {
		return b.tryPeekMPMC()
	}
	if b.mode == ModeMPSC {
		return b.tryPeekMPSC()
	}
	return b.tryPeekSPSCOverwrite()
}

// Peek pins the next readable message, blocking until available or ctx is cancelled.
func (b *ByteRing) Peek(ctx context.Context) (ReadView, error) {
	if b == nil || b.closed.Load() {
		return ReadView{}, ErrClosed
	}
	bo := newBackoff(b.backoffCfg)
	defer bo.close()
	for {
		v, err := b.TryPeek()
		if err == nil {
			bo.reset()
			return v, nil
		}
		if !errors.Is(err, ErrEmpty) {
			return ReadView{}, err
		}
		if err := bo.wait(ctx); err != nil {
			return ReadView{}, err
		}
	}
}

func (b *ByteRing) commitReservation(pos uint64, reservedSize, n int) {
	if b.mode == ModeSPSC && !b.overwrite {
		b.reserved = false
		actualFrameSize := alignUp(spscFrameHdrSize+uint64(n), 8)
		*spscHdrPtr(b.dataBase, pos&b.mask) = packSPSCFrame(spscStateReady, uint32(n))
		b.hdr.Tail.Store(pos + actualFrameSize)
		return
	}
	b.commitReservationSlow(pos, reservedSize, n)
}

//go:noinline
func (b *ByteRing) commitReservationSlow(pos uint64, reservedSize, n int) {
	if b.mode == ModeMPMC {
		b.commitWriteMPMC(pos, pos&b.mask, n)
	} else if b.mode == ModeMPSC {
		b.commitWriteMPSC(pos, reservedSize, n)
	} else {
		b.commitWriteSPSCOverwrite(pos, pos&b.mask, n)
	}
}

func (b *ByteRing) cancelReservation(pos uint64, reservedSize int) {
	if b.mode == ModeSPSC && !b.overwrite {
		b.reserved = false
		return
	}
	b.cancelReservationSlow(pos, reservedSize)
}

//go:noinline
func (b *ByteRing) cancelReservationSlow(pos uint64, reservedSize int) {
	if b.mode == ModeMPMC {
		b.cancelWriteMPMC(pos, pos&b.mask)
	} else if b.mode == ModeMPSC {
		b.cancelWriteMPSC(pos, reservedSize)
	} else {
		b.cancelWriteSPSCOverwrite(pos, pos&b.mask)
	}
}

func (b *ByteRing) releaseView(pos uint64) {
	if b.mode == ModeSPSC && !b.overwrite {
		b.pinned = false
		b.hdr.Head.Store(pos)
		return
	}
	b.releaseViewSlow(pos)
}

//go:noinline
func (b *ByteRing) releaseViewSlow(pos uint64) {
	if b.mode == ModeMPMC {
		b.releaseReadMPMC(pos, pos&b.mask)
	} else if b.mode == ModeMPSC {
		b.releaseReadMPSCFromView(pos)
	} else {
		b.releaseReadSPSCOverwrite(pos, pos&b.mask)
	}
}

// Recover explicitly scans for slots/frames stranded by dead workers and repairs them lock-free.
func (b *ByteRing) Recover() (int, error) {
	if b == nil || b.closed.Load() {
		return 0, ErrClosed
	}
	if !b.autoRecover || b.worker == nil {
		return 0, nil
	}
	var n uint64
	if b.mode == ModeMPMC {
		n = b.recoverOnlineMPMC()
	} else if b.mode == ModeMPSC {
		n = b.recoverOnlineMPSC()
	} else if b.overwrite {
		n = b.recoverOnlineSPSCOverwrite()
	}
	b.worker.clearDeadWorkerTokens()
	return int(n), nil
}

// Stats returns a point-in-time snapshot of ByteRing metrics.
func (b *ByteRing) Stats() RingStats {
	if b == nil || b.closed.Load() {
		return RingStats{Mode: b.mode, Overwrite: b.overwrite, MaxMessageSize: b.maxMsgSize}
	}
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	var length uint64
	if t > h {
		length = t - h
		if length > b.cap {
			length = b.cap
		}
	}
	return RingStats{
		Len:            length,
		Cap:            b.cap,
		Head:           h,
		Tail:           t,
		Dropped:        b.hdr.Dropped.Load(),
		Recovered:      b.hdr.Recovered.Load(),
		ActiveWorkers:  b.worker.activeWorkers(),
		Mode:           b.mode,
		Overwrite:      b.overwrite,
		MaxMessageSize: b.maxMsgSize,
	}
}

// Reset clears queue cursors, counters, and data area while preserving the shared header and WorkerTable.
func (b *ByteRing) Reset() error {
	if b == nil || b.closed.Load() {
		return ErrClosed
	}
	b.hdr.Head.Store(0)
	b.hdr.Tail.Store(0)
	b.hdr.Dropped.Store(0)
	b.hdr.Recovered.Store(0)
	b.cachedHead = 0
	b.cachedTail = 0
	b.reserved = false
	b.pinned = false
	b.prodRecovery.reset()
	b.consRecovery.reset()
	clear(b.dataBuf)
	b.initSlots()
	return nil
}

// Flush synchronously persists dirty pages to the backing file.
func (b *ByteRing) Flush() error {
	if b == nil || b.closed.Load() {
		return ErrClosed
	}
	return b.region.Flush()
}

// Close unregisters this worker's kernel liveness lock and unmaps the shared memory (idempotent).
func (b *ByteRing) Close() error {
	if b == nil {
		return nil
	}
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}
	b.worker.unregister()
	return b.region.Close()
}

// Unlink removes the backing shared memory file.
func (b *ByteRing) Unlink() error {
	if b == nil || b.region == nil {
		return ErrClosed
	}
	return b.region.Unlink()
}

// Path returns the backing file path.
func (b *ByteRing) Path() string {
	if b == nil || b.region == nil {
		return ""
	}
	return b.region.Path()
}

// Created reports whether this call created or force-rebuilt the ring.
func (b *ByteRing) Created() bool {
	if b == nil || b.region == nil {
		return false
	}
	return b.region.Created()
}

func byteSlotLenPtr(base unsafe.Pointer) *uint32 {
	return (*uint32)(unsafe.Add(base, byteSlotLenOff))
}

func byteSlotFlagsPtr(base unsafe.Pointer) *uint32 {
	return (*uint32)(unsafe.Add(base, byteSlotFlagsOff))
}

func byteSlotPayload(base unsafe.Pointer, size int) []byte {
	return unsafe.Slice((*byte)(unsafe.Add(base, byteSlotPayloadOff)), size)
}

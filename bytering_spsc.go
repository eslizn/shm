package shm

import (
	"sync/atomic"
	"unsafe"
)

const (
	spscFrameHdrSize uint64 = 8

	spscStateFree    uint64 = 0
	spscStateWriting uint64 = 1
	spscStateReady   uint64 = 2
	spscStatePadding uint64 = 3
)

func packSPSCFrame(state uint64, payloadLen uint32) uint64 {
	return (state << 32) | uint64(payloadLen)
}

func unpackSPSCFrame(v uint64) (state uint64, payloadLen uint32) {
	return v >> 32, uint32(v)
}

func spscHdrPtr(dataBase unsafe.Pointer, off uint64) *uint64 {
	return (*uint64)(unsafe.Add(dataBase, int(off)))
}

// --- SPSC Normal Mode (8B-aligned variable-length frames, wait-free, local cursor caches) ---

func (b *ByteRing) planSPSCWrite(payloadLen int) (tail uint64, frameOff uint64, padOff uint64, padLen uint64, frameSize uint64, ok bool) {
	frameSize = alignUp(spscFrameHdrSize+uint64(payloadLen), 8)
	t := b.hdr.Tail.Load()
	off := t & b.mask
	rem := b.cap - off
	var need uint64
	if rem >= frameSize {
		need = frameSize
		frameOff = off
	} else {
		need = rem + frameSize
		padOff = off
		padLen = rem
		frameOff = 0
	}
	if b.cap-(t-b.cachedHead) < need {
		b.cachedHead = b.hdr.Head.Load()
		if b.cap-(t-b.cachedHead) < need {
			return 0, 0, 0, 0, 0, false
		}
	}
	return t, frameOff, padOff, padLen, frameSize, true
}

func (b *ByteRing) tryPushSPSCNormal(msg []byte) error {
	if b.reserved {
		return ErrAlreadyReserved
	}
	t, frameOff, padOff, padLen, frameSize, ok := b.planSPSCWrite(len(msg))
	if !ok {
		return ErrFull
	}
	if padLen > 0 {
		*spscHdrPtr(b.dataBase, padOff) = packSPSCFrame(spscStatePadding, uint32(padLen-spscFrameHdrSize))
	}
	if len(msg) > 0 {
		copy(b.dataBuf[frameOff+spscFrameHdrSize:frameOff+spscFrameHdrSize+uint64(len(msg))], msg)
	}
	*spscHdrPtr(b.dataBase, frameOff) = packSPSCFrame(spscStateReady, uint32(len(msg)))
	b.hdr.Tail.Store(t + padLen + frameSize)
	return nil
}

func (b *ByteRing) tryPushBatchSPSCNormal(msgs [][]byte) (int, error) {
	if b.reserved {
		return 0, ErrAlreadyReserved
	}
	t := b.hdr.Tail.Load()
	origT := t
	written := 0
	for i := range msgs {
		msg := msgs[i]
		if len(msg) > b.maxMsgSize {
			if t != origT {
				b.hdr.Tail.Store(t)
			}
			return written, ErrMessageTooLarge
		}
		frameSize := alignUp(spscFrameHdrSize+uint64(len(msg)), 8)
		off := t & b.mask
		rem := b.cap - off
		var padLen, frameOff, need uint64
		if rem >= frameSize {
			need = frameSize
			frameOff = off
		} else {
			need = rem + frameSize
			padLen = rem
			frameOff = 0
		}
		if b.cap-(t-b.cachedHead) < need {
			b.cachedHead = b.hdr.Head.Load()
			if b.cap-(t-b.cachedHead) < need {
				break
			}
		}
		if padLen > 0 {
			*spscHdrPtr(b.dataBase, off) = packSPSCFrame(spscStatePadding, uint32(padLen-spscFrameHdrSize))
		}
		if len(msg) > 0 {
			copy(b.dataBuf[frameOff+spscFrameHdrSize:frameOff+spscFrameHdrSize+uint64(len(msg))], msg)
		}
		*spscHdrPtr(b.dataBase, frameOff) = packSPSCFrame(spscStateReady, uint32(len(msg)))
		t += padLen + frameSize
		written++
	}
	if t != origT {
		b.hdr.Tail.Store(t)
	}
	return written, nil
}

func (b *ByteRing) tryReserveSPSCNormal(size int) (WriteReservation, error) {
	if b.reserved {
		return WriteReservation{}, ErrAlreadyReserved
	}
	t, frameOff, padOff, padLen, _, ok := b.planSPSCWrite(size)
	if !ok {
		return WriteReservation{}, ErrFull
	}
	if padLen > 0 {
		*spscHdrPtr(b.dataBase, padOff) = packSPSCFrame(spscStatePadding, uint32(padLen-spscFrameHdrSize))
	}
	b.reserved = true
	start := frameOff + spscFrameHdrSize
	end := start + uint64(size)
	return WriteReservation{
		ring: b,
		buf:  b.dataBuf[start:end:end],
		pos:  t + padLen, // Start of actual frame (after any wrap padding).
	}, nil
}

func (b *ByteRing) nextSPSCRead() (nextHead uint64, payload []byte, ok bool) {
	for {
		h := b.hdr.Head.Load()
		if b.cachedTail-h == 0 {
			b.cachedTail = b.hdr.Tail.Load()
			if b.cachedTail-h == 0 {
				return 0, nil, false
			}
		}
		off := h & b.mask
		w := *spscHdrPtr(b.dataBase, off)
		state, plen := unpackSPSCFrame(w)
		if state == spscStatePadding {
			rem := b.cap - off
			b.hdr.Head.Store(h + rem)
			continue
		}
		if state != spscStateReady {
			return 0, nil, false
		}
		frameSize := alignUp(spscFrameHdrSize+uint64(plen), 8)
		start := off + spscFrameHdrSize
		end := start + uint64(plen)
		return h + frameSize, b.dataBuf[start:end:end], true
	}
}

func (b *ByteRing) tryPopSPSCNormal(dst []byte) ([]byte, error) {
	if b.pinned {
		return nil, ErrAlreadyPinned
	}
	nextHead, payload, ok := b.nextSPSCRead()
	if !ok {
		return nil, ErrEmpty
	}
	if len(dst) < len(payload) {
		return nil, ErrBufferTooSmall
	}
	copy(dst, payload)
	b.hdr.Head.Store(nextHead)
	return dst[:len(payload)], nil
}

func (b *ByteRing) tryPeekSPSCNormal() (ReadView, error) {
	if b.pinned {
		return ReadView{}, ErrAlreadyPinned
	}
	nextHead, payload, ok := b.nextSPSCRead()
	if !ok {
		return ReadView{}, ErrEmpty
	}
	b.pinned = true
	return ReadView{
		ring: b,
		buf:  payload,
		pos:  nextHead,
	}, nil
}

func (b *ByteRing) tryConsumeBatchSPSCNormal(maxCount int, fn func(msg []byte) bool) (int, error) {
	if b.pinned {
		return 0, ErrAlreadyPinned
	}
	h := b.hdr.Head.Load()
	startH := h
	flushThreshold := b.cap >> 1
	b.pinned = true
	consumed := 0
	for consumed < maxCount {
		if b.cachedTail-h == 0 {
			b.cachedTail = b.hdr.Tail.Load()
			if b.cachedTail-h == 0 {
				break
			}
		}
		off := h & b.mask
		w := *spscHdrPtr(b.dataBase, off)
		state, plen := unpackSPSCFrame(w)
		if state == spscStatePadding {
			h += b.cap - off
			if h-startH >= flushThreshold {
				b.hdr.Head.Store(h)
				startH = h
			}
			continue
		}
		if state != spscStateReady {
			break
		}
		frameSize := alignUp(spscFrameHdrSize+uint64(plen), 8)
		start := off + spscFrameHdrSize
		end := start + uint64(plen)
		keepGoing := fn(b.dataBuf[start:end:end])
		h += frameSize
		consumed++
		if h-startH >= flushThreshold {
			b.hdr.Head.Store(h)
			startH = h
		}
		if !keepGoing {
			break
		}
	}
	b.pinned = false
	if h != startH {
		b.hdr.Head.Store(h)
	}
	return consumed, nil
}

// --- SPSC Overwrite Mode (fixed-slot 62-bit monotonic seq + owner token, ABA-free, -race safe) ---

func (b *ByteRing) slotBase(idx uint64) unsafe.Pointer {
	return unsafe.Add(b.dataBase, int(idx*b.slotStride))
}

func (b *ByteRing) claimWriteSPSCOverwrite() (pos uint64, idx uint64, err error) {
	if b.reserved {
		return 0, 0, ErrAlreadyReserved
	}
	t := b.hdr.Tail.Load()
	idx = t & b.mask
	base := b.slotBase(idx)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	myTok := b.worker.token

	for spins := 0; spins < 8; spins++ {
		h := b.hdr.Head.Load()
		seq := atomic.LoadUint64(sp)
		if t-h < b.cap {
			if seq == t*4+slotStateFree {
				if b.autoRecover {
					atomic.StoreUint64(op, myTok)
				}
				b.prodRecovery.reset()
				return t, idx, nil
			}
			// Slot may be stranded by a dead consumer/producer; only probe after CheckThreshold stalls.
			if shouldProbe, timedOut := b.prodRecovery.observe(t); shouldProbe {
				if b.recoverOverwriteAt(t, timedOut) > 0 {
					continue
				}
			}
			return 0, 0, ErrSlotPinned
		}
		if atomic.CompareAndSwapUint64(sp, h*4+slotStateReady, h*4+slotStateEvicting) {
			if b.autoRecover {
				atomic.StoreUint64(op, myTok)
			}
			b.hdr.Head.CompareAndSwap(h, h+1)
			b.hdr.Dropped.Add(1)
			b.prodRecovery.reset()
			return t, idx, nil
		}
	}

	if shouldProbe, timedOut := b.prodRecovery.observe(t); shouldProbe {
		if b.recoverOverwriteAt(t, timedOut) > 0 {
			h := b.hdr.Head.Load()
			if t-h < b.cap && atomic.LoadUint64(sp) == t*4+slotStateFree {
				if b.autoRecover {
					atomic.StoreUint64(op, myTok)
				}
				b.prodRecovery.reset()
				return t, idx, nil
			}
		}
	}
	return 0, 0, ErrSlotPinned
}

func (b *ByteRing) tryPushSPSCOverwrite(msg []byte) error {
	t, idx, err := b.claimWriteSPSCOverwrite()
	if err != nil {
		return err
	}
	base := b.slotBase(idx)
	*byteSlotLenPtr(base) = uint32(len(msg))
	*byteSlotFlagsPtr(base) = 0
	if len(msg) > 0 {
		copy(byteSlotPayload(base, len(msg)), msg)
	}
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), t*4+slotStateReady)
	b.hdr.Tail.Store(t + 1)
	return nil
}

func (b *ByteRing) tryReserveSPSCOverwrite(size int) (WriteReservation, error) {
	t, idx, err := b.claimWriteSPSCOverwrite()
	if err != nil {
		return WriteReservation{}, err
	}
	base := b.slotBase(idx)
	b.reserved = true
	return WriteReservation{
		ring: b,
		buf:  byteSlotPayload(base, size),
		pos:  t,
	}, nil
}

func (b *ByteRing) commitWriteSPSCOverwrite(pos, idx uint64, n int) {
	b.reserved = false
	base := b.slotBase(idx)
	*byteSlotLenPtr(base) = uint32(n)
	*byteSlotFlagsPtr(base) = 0
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateReady)
	b.hdr.Tail.Store(pos + 1)
}

func (b *ByteRing) cancelWriteSPSCOverwrite(pos, idx uint64) {
	b.reserved = false
	base := b.slotBase(idx)
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateFree)
}

func (b *ByteRing) claimReadSPSCOverwrite() (pos uint64, idx uint64, err error) {
	if b.pinned {
		return 0, 0, ErrAlreadyPinned
	}
	myTok := b.worker.token
	for spins := 0; spins < 8; spins++ {
		h := b.hdr.Head.Load()
		t := b.hdr.Tail.Load()
		if h >= t {
			b.consRecovery.reset()
			return 0, 0, ErrEmpty
		}
		idx = h & b.mask
		base := b.slotBase(idx)
		sp := slotSeqPtr(base)
		op := slotOwnerPtr(base)
		seq := atomic.LoadUint64(sp)
		if seq == h*4+slotStateReady {
			if atomic.CompareAndSwapUint64(sp, h*4+slotStateReady, h*4+slotStateReading) {
				if b.autoRecover {
					atomic.StoreUint64(op, myTok)
				}
				b.consRecovery.reset()
				return h, idx, nil
			}
			continue
		}
		if seq == h*4+slotStateEvicting || seq == h*4+slotStateReading {
			if shouldProbe, timedOut := b.consRecovery.observe(h); shouldProbe {
				if b.recoverOverwriteAt(h+b.cap, timedOut) > 0 {
					continue
				}
			}
		}
	}
	return 0, 0, ErrEmpty
}

func (b *ByteRing) tryPopSPSCOverwrite(dst []byte) ([]byte, error) {
	if b.pinned {
		return nil, ErrAlreadyPinned
	}
	myTok := b.worker.token
	for spins := 0; spins < 8; spins++ {
		h := b.hdr.Head.Load()
		t := b.hdr.Tail.Load()
		if h >= t {
			b.consRecovery.reset()
			return nil, ErrEmpty
		}
		idx := h & b.mask
		base := b.slotBase(idx)
		sp := slotSeqPtr(base)
		op := slotOwnerPtr(base)
		seq := atomic.LoadUint64(sp)
		if seq == h*4+slotStateReady {
			if !atomic.CompareAndSwapUint64(sp, h*4+slotStateReady, h*4+slotStateReading) {
				continue
			}
			if b.autoRecover {
				atomic.StoreUint64(op, myTok)
			}
			b.consRecovery.reset()
			n := int(*byteSlotLenPtr(base))
			if len(dst) < n {
				// Return slot to Ready without advancing Head so message is not lost.
				if b.autoRecover {
					atomic.StoreUint64(op, 0)
				}
				atomic.StoreUint64(sp, h*4+slotStateReady)
				return nil, ErrBufferTooSmall
			}
			if n > 0 {
				copy(dst, byteSlotPayload(base, n))
			}
			b.hdr.Head.CompareAndSwap(h, h+1)
			if b.autoRecover {
				atomic.StoreUint64(op, 0)
			}
			atomic.StoreUint64(sp, (h+b.cap)*4+slotStateFree)
			return dst[:n], nil
		}
		if seq == h*4+slotStateEvicting || seq == h*4+slotStateReading {
			if shouldProbe, timedOut := b.consRecovery.observe(h); shouldProbe {
				if b.recoverOverwriteAt(h+b.cap, timedOut) > 0 {
					continue
				}
			}
		}
	}
	return nil, ErrEmpty
}

func (b *ByteRing) tryPeekSPSCOverwrite() (ReadView, error) {
	h, idx, err := b.claimReadSPSCOverwrite()
	if err != nil {
		return ReadView{}, err
	}
	base := b.slotBase(idx)
	n := int(*byteSlotLenPtr(base))
	b.pinned = true
	return ReadView{
		ring: b,
		buf:  byteSlotPayload(base, n),
		pos:  h,
	}, nil
}

func (b *ByteRing) releaseReadSPSCOverwrite(pos, idx uint64) {
	b.pinned = false
	base := b.slotBase(idx)
	b.hdr.Head.CompareAndSwap(pos, pos+1)
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), (pos+b.cap)*4+slotStateFree)
}

func (b *ByteRing) recoverOverwriteAt(writePos uint64, timedOut bool) uint64 {
	if !b.autoRecover || b.worker == nil {
		return 0
	}
	base := b.slotBase(writePos & b.mask)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	seq := atomic.LoadUint64(sp)
	state := seq & 3
	if state != slotStateReading && state != slotStateEvicting {
		return 0
	}
	oldPos := seq >> 2
	if oldPos+b.cap != writePos {
		return 0
	}
	tok := atomic.LoadUint64(op)
	dead := b.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && b.worker.hasAnyDeadWorker()) {
		return 0
	}
	if atomic.LoadUint64(sp) != seq {
		return 0
	}
	if tok != 0 && !atomic.CompareAndSwapUint64(op, tok, 0) {
		return 0
	}
	b.hdr.Head.CompareAndSwap(oldPos, oldPos+1)
	if atomic.CompareAndSwapUint64(sp, seq, writePos*4+slotStateFree) {
		b.hdr.Recovered.Add(1)
		return 1
	}
	return 0
}

func (b *ByteRing) recoverOnlineSPSCOverwrite() uint64 {
	if !b.autoRecover || b.worker == nil {
		return 0
	}
	var repaired uint64
	t := b.hdr.Tail.Load()
	h := b.hdr.Head.Load()
	for i := uint64(0); i < b.cap; i++ {
		base := b.slotBase(i)
		sp := slotSeqPtr(base)
		op := slotOwnerPtr(base)
		seq := atomic.LoadUint64(sp)
		state := seq & 3
		if state != slotStateReading && state != slotStateEvicting {
			continue
		}
		tok := atomic.LoadUint64(op)
		if !b.worker.isOwnerDead(tok) {
			continue
		}
		if atomic.LoadUint64(sp) != seq {
			continue
		}
		oldPos := seq >> 2
		if !atomic.CompareAndSwapUint64(op, tok, 0) {
			continue
		}
		if oldPos == h || oldPos < t {
			b.hdr.Head.CompareAndSwap(oldPos, oldPos+1)
		}
		if atomic.CompareAndSwapUint64(sp, seq, (oldPos+b.cap)*4+slotStateFree) {
			repaired++
		}
	}
	if repaired > 0 {
		b.hdr.Recovered.Add(repaired)
	}
	return repaired
}

func (b *ByteRing) coldRepairSPSCOverwrite() uint64 {
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	if h > t || t-h > b.cap {
		b.hdr.Head.Store(0)
		b.hdr.Tail.Store(0)
		b.initSlots()
		return b.cap
	}
	for h < t {
		idx := h & b.mask
		base := b.slotBase(idx)
		seq := atomic.LoadUint64(slotSeqPtr(base))
		if seq == h*4+slotStateReady {
			break
		}
		atomic.StoreUint64(slotOwnerPtr(base), 0)
		atomic.StoreUint64(slotSeqPtr(base), (h+b.cap)*4+slotStateFree)
		h++
		repaired++
	}
	// Verify no interior slot in [h, t) is corrupted; never fabricate Ready over uninitialized data.
	for pos := h; pos < t; pos++ {
		base := b.slotBase(pos & b.mask)
		if atomic.LoadUint64(slotSeqPtr(base)) != pos*4+slotStateReady {
			b.hdr.Head.Store(0)
			b.hdr.Tail.Store(0)
			b.initSlots()
			return repaired + b.cap
		}
	}
	b.hdr.Head.Store(h)

	for i := uint64(0); i < b.cap; i++ {
		pos := h + ((i - (h & b.mask)) & b.mask)
		base := b.slotBase(i)
		atomic.StoreUint64(slotOwnerPtr(base), 0)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		if pos >= t && seq != pos*4+slotStateFree {
			atomic.StoreUint64(sp, pos*4+slotStateFree)
			repaired++
		}
	}
	return repaired
}

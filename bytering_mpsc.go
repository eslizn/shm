package shm

import (
	"sync/atomic"
	"unsafe"
)

// Aeron-style 16B-aligned variable-length MPSC frames:
//   Word0 (atomic.Uint64): bits[0..31] = payloadLen | bits[32..35] = state | bits[36..63] = frameSize
//   Word1 (atomic.Uint64): ownerToken
// Strict producer write order: optional wrap FramePadding -> Word1 = ownerToken ->
// Word0 = FrameWriting|frameSize -> copy payload -> Word0 = FrameReady|frameSize|payloadLen.

const (
	mpscFrameHdrSize uint64 = 16
	mpscMaxFrameSize uint64 = (1 << 28) - 16

	mpscStateFree    uint64 = 0
	mpscStateWriting uint64 = 1
	mpscStateReady   uint64 = 2
	mpscStatePadding uint64 = 3
	mpscStateSkipped uint64 = 4
)

func packMPSC(state uint64, frameSize uint64, payloadLen uint32) uint64 {
	return (frameSize << 36) | ((state & 0xF) << 32) | uint64(payloadLen)
}

func unpackMPSC(w uint64) (state uint64, frameSize uint64, payloadLen uint32) {
	return (w >> 32) & 0xF, w >> 36, uint32(w)
}

func mpscWord0Ptr(dataBase unsafe.Pointer, off uint64) *uint64 {
	return (*uint64)(unsafe.Add(dataBase, int(off)))
}

func mpscWord1Ptr(dataBase unsafe.Pointer, off uint64) *uint64 {
	return (*uint64)(unsafe.Add(dataBase, int(off)+8))
}

func (b *ByteRing) claimWriteMPSC(payloadLen int) (frameOff uint64, frameSize uint64, ok bool) {
	frameSize = alignUp(mpscFrameHdrSize+uint64(payloadLen), 16)
	myTok := b.worker.token
	for {
		t := b.hdr.Tail.Load()
		h := b.hdr.Head.Load()
		off := t & b.mask
		rem := b.cap - off
		var totalNeed, padLen uint64
		if rem >= frameSize {
			totalNeed = frameSize
			frameOff = off
		} else {
			totalNeed = rem + frameSize
			padLen = rem
			frameOff = 0
		}
		if b.cap-(t-h) < totalNeed {
			return 0, 0, false
		}
		if !b.hdr.Tail.CompareAndSwap(t, t+totalNeed) {
			continue
		}
		if padLen > 0 {
			atomic.StoreUint64(mpscWord0Ptr(b.dataBase, off), packMPSC(mpscStatePadding, padLen, 0))
		}
		if b.autoRecover {
			atomic.StoreUint64(mpscWord1Ptr(b.dataBase, frameOff), myTok)
		}
		atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), packMPSC(mpscStateWriting, frameSize, 0))
		return frameOff, frameSize, true
	}
}

func (b *ByteRing) tryPushMPSC(msg []byte) error {
	frameOff, frameSize, ok := b.claimWriteMPSC(len(msg))
	if !ok {
		return ErrFull
	}
	if len(msg) > 0 {
		copy(b.dataBuf[frameOff+mpscFrameHdrSize:frameOff+mpscFrameHdrSize+uint64(len(msg))], msg)
	}
	atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), packMPSC(mpscStateReady, frameSize, uint32(len(msg))))
	return nil
}

func (b *ByteRing) tryReserveMPSC(size int) (WriteReservation, error) {
	frameOff, _, ok := b.claimWriteMPSC(size)
	if !ok {
		return WriteReservation{}, ErrFull
	}
	start := frameOff + mpscFrameHdrSize
	end := start + uint64(size)
	return WriteReservation{
		ring: b,
		buf:  b.dataBuf[start:end:end],
		pos:  frameOff,
	}, nil
}

func (b *ByteRing) commitWriteMPSC(frameOff uint64, reservedSize int, n int) {
	frameSize := alignUp(mpscFrameHdrSize+uint64(reservedSize), 16)
	atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), packMPSC(mpscStateReady, frameSize, uint32(n)))
}

func (b *ByteRing) cancelWriteMPSC(frameOff uint64, reservedSize int) {
	frameSize := alignUp(mpscFrameHdrSize+uint64(reservedSize), 16)
	atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), packMPSC(mpscStateSkipped, frameSize, 0))
}

func (b *ByteRing) clearAndAdvanceMPSC(frameOff, frameSize, nextHead uint64) {
	// Zero payload non-atomically, then clear Word1 and Word0 atomically to remain 100% -race clean
	// even if another producer invokes Recover() concurrently.
	if frameSize > mpscFrameHdrSize {
		clear(b.dataBuf[frameOff+mpscFrameHdrSize : frameOff+frameSize])
	}
	if b.autoRecover {
		atomic.StoreUint64(mpscWord1Ptr(b.dataBase, frameOff), 0)
	}
	atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), 0)
	b.hdr.Head.Store(nextHead)
}

func (b *ByteRing) nextMPSCRead() (nextHead uint64, frameOff uint64, frameSize uint64, payload []byte, ok bool) {
	for {
		h := b.hdr.Head.Load()
		t := b.hdr.Tail.Load()
		if h >= t {
			b.consRecovery.reset()
			return 0, 0, 0, nil, false
		}
		off := h & b.mask
		w0Ptr := mpscWord0Ptr(b.dataBase, off)
		w0 := atomic.LoadUint64(w0Ptr)
		state, fsize, plen := unpackMPSC(w0)
		switch state {
		case mpscStatePadding:
			rem := b.cap - off
			if fsize == 0 || fsize > rem {
				fsize = rem
			}
			b.clearAndAdvanceMPSC(off, fsize, h+fsize)
			b.consRecovery.reset()
			continue
		case mpscStateSkipped:
			if fsize < mpscFrameHdrSize || fsize > b.cap-off {
				return 0, 0, 0, nil, false
			}
			b.clearAndAdvanceMPSC(off, fsize, h+fsize)
			b.consRecovery.reset()
			continue
		case mpscStateReady:
			if fsize < mpscFrameHdrSize || fsize > b.cap-off || uint64(plen)+mpscFrameHdrSize > fsize {
				return 0, 0, 0, nil, false
			}
			b.consRecovery.reset()
			start := off + mpscFrameHdrSize
			end := start + uint64(plen)
			return h + fsize, off, fsize, b.dataBuf[start:end:end], true
		case mpscStateWriting:
			if shouldProbe, timedOut := b.consRecovery.observe(h); shouldProbe {
				if b.recoverMPSCAt(off, w0, fsize, timedOut) {
					continue
				}
			}
			return 0, 0, 0, nil, false
		default: // mpscStateFree: producer won Tail.CAS but hasn't stored Word0 yet (or crashed in ~2ns window).
			if shouldProbe, timedOut := b.consRecovery.observe(h); shouldProbe && timedOut && b.worker.hasAnyDeadWorker() {
				b.clearMPSCRangeAtomic(h, t)
				b.hdr.Head.Store(t)
				b.hdr.Recovered.Add(1)
				b.consRecovery.reset()
				return 0, 0, 0, nil, false
			}
			return 0, 0, 0, nil, false
		}
	}
}

func (b *ByteRing) tryPopMPSC(dst []byte) ([]byte, error) {
	if b.pinned {
		return nil, ErrAlreadyPinned
	}
	nextHead, frameOff, frameSize, payload, ok := b.nextMPSCRead()
	if !ok {
		return nil, ErrEmpty
	}
	if len(dst) < len(payload) {
		return nil, ErrBufferTooSmall
	}
	if len(payload) > 0 {
		copy(dst, payload)
	}
	b.clearAndAdvanceMPSC(frameOff, frameSize, nextHead)
	return dst[:len(payload)], nil
}

func (b *ByteRing) tryPeekMPSC() (ReadView, error) {
	if b.pinned {
		return ReadView{}, ErrAlreadyPinned
	}
	nextHead, _, _, payload, ok := b.nextMPSCRead()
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

func (b *ByteRing) releaseReadMPSC(nextHead, frameOff, frameSize uint64) {
	b.pinned = false
	b.clearAndAdvanceMPSC(frameOff, frameSize, nextHead)
}

func (b *ByteRing) releaseReadMPSCFromView(nextHead uint64) {
	if !b.pinned {
		return
	}
	h := b.hdr.Head.Load()
	frameOff := h & b.mask
	b.pinned = false
	if nextHead > h && nextHead-h <= b.cap-frameOff {
		b.clearAndAdvanceMPSC(frameOff, nextHead-h, nextHead)
	}
}

func (b *ByteRing) recoverMPSCAt(off, w0, fsize uint64, timedOut bool) bool {
	if !b.autoRecover || b.worker == nil {
		return false
	}
	if fsize < mpscFrameHdrSize || fsize > b.cap-off {
		return false
	}
	w1Ptr := mpscWord1Ptr(b.dataBase, off)
	w0Ptr := mpscWord0Ptr(b.dataBase, off)
	tok := atomic.LoadUint64(w1Ptr)
	dead := b.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && b.worker.hasAnyDeadWorker()) {
		return false
	}
	if atomic.LoadUint64(w0Ptr) != w0 {
		return false
	}
	if atomic.CompareAndSwapUint64(w0Ptr, w0, packMPSC(mpscStateSkipped, fsize, 0)) {
		b.hdr.Recovered.Add(1)
		return true
	}
	return false
}

func (b *ByteRing) recoverOnlineMPSC() uint64 {
	if !b.autoRecover || b.worker == nil {
		return 0
	}
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	for pos := h; pos < t; {
		off := pos & b.mask
		w0Ptr := mpscWord0Ptr(b.dataBase, off)
		w0 := atomic.LoadUint64(w0Ptr)
		state, fsize, _ := unpackMPSC(w0)
		switch state {
		case mpscStatePadding:
			rem := b.cap - off
			if fsize == 0 || fsize > rem {
				fsize = rem
			}
			pos += fsize
		case mpscStateReady, mpscStateSkipped:
			if fsize < mpscFrameHdrSize || fsize > b.cap-off {
				return repaired
			}
			pos += fsize
		case mpscStateWriting:
			if fsize < mpscFrameHdrSize || fsize > b.cap-off {
				return repaired
			}
			if b.recoverMPSCAt(off, w0, fsize, false) {
				repaired++
			}
			pos += fsize
		default:
			// Uninitialized frame (2ns crash window); stop scanning.
			return repaired
		}
	}
	return repaired
}

func (b *ByteRing) coldRepairMPSC() uint64 {
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	if h > t || t-h > b.cap {
		b.hdr.Head.Store(0)
		b.hdr.Tail.Store(0)
		clear(b.dataBuf)
		return 1
	}
	for pos := h; pos < t; {
		off := pos & b.mask
		w0Ptr := mpscWord0Ptr(b.dataBase, off)
		w0 := atomic.LoadUint64(w0Ptr)
		state, fsize, _ := unpackMPSC(w0)
		switch state {
		case mpscStatePadding:
			rem := b.cap - off
			if fsize == 0 || fsize > rem {
				fsize = rem
			}
			pos += fsize
		case mpscStateReady, mpscStateSkipped:
			if fsize < mpscFrameHdrSize || fsize > b.cap-off {
				if pos == h {
					b.hdr.Head.Store(t)
					clear(b.dataBuf)
				} else {
					b.hdr.Tail.Store(pos)
					b.clearMPSCRange(pos, t)
				}
				return repaired + 1
			}
			pos += fsize
		case mpscStateWriting:
			if fsize < mpscFrameHdrSize || fsize > b.cap-off {
				if pos == h {
					b.hdr.Head.Store(t)
					clear(b.dataBuf)
				} else {
					b.hdr.Tail.Store(pos)
					b.clearMPSCRange(pos, t)
				}
				return repaired + 1
			}
			atomic.StoreUint64(mpscWord1Ptr(b.dataBase, off), 0)
			atomic.StoreUint64(w0Ptr, packMPSC(mpscStateSkipped, fsize, 0))
			repaired++
			pos += fsize
		default: // mpscStateFree
			if pos == h {
				b.hdr.Head.Store(t)
				clear(b.dataBuf)
			} else {
				// Preserve all valid frames in [h, pos) and truncate Tail.
				b.hdr.Tail.Store(pos)
				b.clearMPSCRange(pos, t)
			}
			return repaired + 1
		}
	}
	return repaired
}

func (b *ByteRing) clearMPSCRange(fromPos, toPos uint64) {
	for p := fromPos; p < toPos; {
		off := p & b.mask
		chunk := b.cap - off
		if p+chunk > toPos {
			chunk = toPos - p
		}
		clear(b.dataBuf[off : off+chunk])
		p += chunk
	}
}

func (b *ByteRing) clearMPSCRangeAtomic(fromPos, toPos uint64) {
	// Zero all 8-byte words across [fromPos, toPos) atomically to remain 100% -race clean.
	for p := fromPos; p < toPos; p += 8 {
		off := p & b.mask
		atomic.StoreUint64(mpscWord0Ptr(b.dataBase, off), 0)
	}
}

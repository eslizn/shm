package shm

import (
	"fmt"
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
//
// Cursors are monotonic and compared with signed differences, so the cursor caches of every
// attached handle stay valid across Reset (Head moved forward to Tail) and role takeovers.
// The SPSC overwrite mode uses the shared fixed-slot engine (ring_core.go / bytering_mpmc.go).

// spscFree returns the free bytes at Tail t, refreshing the cached Head if fewer than need.
func (b *ByteRing) spscFree(t, need uint64) uint64 {
	free := b.cap - (t - b.prod.cached)
	if free < need || free > b.cap {
		b.prod.cached = b.hdr.Head.Load()
		free = b.cap - (t - b.prod.cached)
		if free > b.cap {
			return 0
		}
	}
	return free
}

// planSPSCWrite computes the placement of a payloadLen frame at Tail t.
func (b *ByteRing) planSPSCWrite(t uint64, payloadLen int) (frameOff, padLen, frameSize uint64, ok bool) {
	frameSize = alignUp(spscFrameHdrSize+uint64(payloadLen), 8)
	off := t & b.mask
	rem := b.cap - off
	need := frameSize
	frameOff = off
	if rem < frameSize {
		need = rem + frameSize
		padLen = rem
		frameOff = 0
	}
	if b.spscFree(t, need) < need {
		return 0, 0, 0, false
	}
	return frameOff, padLen, frameSize, true
}

func (b *ByteRing) writeSPSCPadding(t, padLen uint64) {
	if padLen > 0 {
		*spscHdrPtr(b.dataBase, t&b.mask) = packSPSCFrame(spscStatePadding, uint32(padLen-spscFrameHdrSize))
	}
}

func (b *ByteRing) prodSPSCReady() error {
	if !b.prod.role {
		if err := b.ensureProd(); err != nil {
			return err
		}
	}
	if b.prod.busy {
		return ErrAlreadyReserved
	}
	return nil
}

func (b *ByteRing) consSPSCReady() error {
	if !b.cons.role {
		if err := b.ensureCons(); err != nil {
			return err
		}
	}
	if b.cons.busy {
		return ErrAlreadyPinned
	}
	return nil
}

func (b *ByteRing) tryPushSPSCNormal(msg []byte) error {
	if err := b.prodSPSCReady(); err != nil {
		return err
	}
	t := b.hdr.Tail.Load()
	frameOff, padLen, frameSize, ok := b.planSPSCWrite(t, len(msg))
	if !ok {
		return ErrFull
	}
	b.writeSPSCPadding(t, padLen)
	if len(msg) > 0 {
		copy(b.dataBuf[frameOff+spscFrameHdrSize:frameOff+spscFrameHdrSize+uint64(len(msg))], msg)
	}
	*spscHdrPtr(b.dataBase, frameOff) = packSPSCFrame(spscStateReady, uint32(len(msg)))
	b.hdr.Tail.Store(t + padLen + frameSize)
	return nil
}

func (b *ByteRing) tryPushBatchSPSCNormal(msgs [][]byte) (int, error) {
	if err := b.prodSPSCReady(); err != nil {
		return 0, err
	}
	t := b.hdr.Tail.Load()
	origT := t
	written := 0
	var err error
	for i := range msgs {
		msg := msgs[i]
		if len(msg) > b.maxMsgSize {
			err = errMessageTooLarge(len(msg), b.maxMsgSize)
			break
		}
		frameOff, padLen, frameSize, ok := b.planSPSCWrite(t, len(msg))
		if !ok {
			break
		}
		b.writeSPSCPadding(t, padLen)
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
	return written, err
}

func (b *ByteRing) tryReserveSPSCNormal(size int) (WriteReservation, error) {
	if err := b.prodSPSCReady(); err != nil {
		return WriteReservation{}, err
	}
	t := b.hdr.Tail.Load()
	frameOff, padLen, _, ok := b.planSPSCWrite(t, size)
	if !ok {
		return WriteReservation{}, ErrFull
	}
	b.writeSPSCPadding(t, padLen)
	b.prod.busy = true
	start := frameOff + spscFrameHdrSize
	end := start + uint64(size)
	return WriteReservation{
		ring: b,
		buf:  b.dataBuf[start:end:end],
		pos:  t + padLen, // Start of the actual frame (after any wrap padding).
	}, nil
}

//go:noinline
func errCorruptedSPSCFrame(h, w uint64) error {
	return fmt.Errorf("%w: invalid SPSC frame header %#x at position %d", ErrCorrupted, w, h)
}

// nextSPSCRead locates the next readable frame at Head h (skipping wrap padding, which is
// committed to Head immediately). ok=false with err=nil means empty.
func (b *ByteRing) nextSPSCRead(h uint64) (head, nextHead uint64, payload []byte, err error) {
	for {
		if int64(b.cons.cached-h) <= 0 {
			b.cons.cached = b.hdr.Tail.Load()
			if int64(b.cons.cached-h) <= 0 {
				return h, 0, nil, ErrEmpty
			}
		}
		off := h & b.mask
		rem := b.cap - off
		w := *spscHdrPtr(b.dataBase, off)
		state, plen := unpackSPSCFrame(w)
		if state == spscStatePadding {
			if int64(h+rem-b.cons.cached) > 0 {
				return h, 0, nil, errCorruptedSPSCFrame(h, w)
			}
			h += rem
			b.hdr.Head.Store(h)
			continue
		}
		frameSize := alignUp(spscFrameHdrSize+uint64(plen), 8)
		if state != spscStateReady || int(plen) > b.maxMsgSize || frameSize > rem ||
			int64(h+frameSize-b.cons.cached) > 0 {
			return h, 0, nil, errCorruptedSPSCFrame(h, w)
		}
		start := off + spscFrameHdrSize
		end := start + uint64(plen)
		return h, h + frameSize, b.dataBuf[start:end:end], nil
	}
}

func (b *ByteRing) tryPopSPSCNormal(dst []byte) ([]byte, error) {
	if err := b.consSPSCReady(); err != nil {
		return nil, err
	}
	_, nextHead, payload, err := b.nextSPSCRead(b.hdr.Head.Load())
	if err != nil {
		return nil, err
	}
	if len(dst) < len(payload) {
		return nil, ErrBufferTooSmall
	}
	copy(dst, payload)
	b.hdr.Head.Store(nextHead)
	return dst[:len(payload)], nil
}

func (b *ByteRing) tryPeekSPSCNormal() (ReadView, error) {
	if err := b.consSPSCReady(); err != nil {
		return ReadView{}, err
	}
	_, nextHead, payload, err := b.nextSPSCRead(b.hdr.Head.Load())
	if err != nil {
		return ReadView{}, err
	}
	b.cons.busy = true
	return ReadView{
		ring: b,
		buf:  payload,
		pos:  nextHead,
	}, nil
}

// spscBatchState carries TryConsumeBatch progress so that a deferred finisher can publish Head
// even if fn panics.
type spscBatchState struct {
	b      *ByteRing
	h      uint64
	startH uint64
}

func (s *spscBatchState) finish() {
	s.b.cons.busy = false
	if s.h != s.startH {
		s.b.hdr.Head.Store(s.h)
	}
}

func (b *ByteRing) tryConsumeBatchSPSCNormal(maxCount int, fn func(msg []byte) bool) (int, error) {
	if err := b.consSPSCReady(); err != nil {
		return 0, err
	}
	h := b.hdr.Head.Load()
	st := spscBatchState{b: b, h: h, startH: h}
	b.cons.busy = true
	// The in-flight frame is accounted (st.h advanced) before fn runs, so a panic in fn consumes it.
	defer st.finish()
	flushThreshold := b.cap >> 1
	consumed := 0
	for consumed < maxCount && !b.closed.Load() {
		head, nextHead, payload, err := b.nextSPSCRead(st.h)
		if head != st.h {
			// Padding was skipped (and already published to Head).
			st.h = head
			st.startH = head
		}
		if err != nil {
			if err == ErrEmpty {
				return consumed, nil
			}
			return consumed, err
		}
		if st.h-st.startH >= flushThreshold {
			b.hdr.Head.Store(st.h)
			st.startH = st.h
		}
		st.h = nextHead
		consumed++
		if !fn(payload) {
			break
		}
	}
	return consumed, nil
}

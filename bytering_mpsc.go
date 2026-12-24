package shm

import (
	"fmt"
	"sync/atomic"
	"unsafe"
)

// Aeron-style 16B-aligned variable-length MPSC frames:
//   Word0 (atomic.Uint64): bits[0..31] = payloadLen | bits[32..35] = state | bits[36..63] = frameSize
//   Word1 (atomic.Uint64): ownerToken
// Strict producer write order: journal (ClaimPos, ClaimSize) -> Tail CAS -> optional wrap
// FramePadding -> Word1 = ownerToken -> Word0 = FrameWriting|frameSize -> clear journal ->
// copy payload -> Word0 = FrameReady|frameSize|payloadLen.
//
// The producer journal (in the producer's WorkerTable entry) covers the window between the Tail
// CAS and the Writing header, where a crash would otherwise leave an anonymous hole at Head.
// The consumer journal (ConsClaimPos/ConsClaimSize in the ring header) covers clearing a consumed
// frame, so that a consumer crash never leaves a half-cleared frame behind Head.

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

//go:noinline
func errCorruptedMPSCFrame(pos, w0 uint64) error {
	return fmt.Errorf("%w: invalid MPSC frame header %#x at position %d", ErrCorrupted, w0, pos)
}

// mpscFrameSane validates a non-padding frame header at offset off with span bytes until Tail.
func (b *ByteRing) mpscFrameSane(off, span, w0 uint64) bool {
	state, fsize, plen := unpackMPSC(w0)
	if fsize < mpscFrameHdrSize || fsize%16 != 0 || fsize > b.cap-off || fsize > span {
		return false
	}
	switch state {
	case mpscStateReady:
		return int(plen) <= b.maxMsgSize && uint64(plen)+mpscFrameHdrSize <= fsize
	case mpscStateWriting, mpscStateSkipped:
		return true
	}
	return false
}

// --- Producer ---

func (b *ByteRing) claimWriteMPSC(payloadLen int) (frameOff uint64, frameSize uint64, err error) {
	frameSize = alignUp(mpscFrameHdrSize+uint64(payloadLen), 16)
	j := b.worker.entry() // nil when crash recovery is disabled
	journaled := false
	for {
		h := b.hdr.Head.Load()
		t := b.hdr.Tail.Load()
		if int64(t-h) < 0 || t-h > b.cap {
			// Stale snapshot: Head moved past our Tail snapshot, or Head was loaded so long before
			// Tail that the ring wrapped in between (b.cap-(t-h) would underflow).
			continue
		}
		off := t & b.mask
		rem := b.cap - off
		totalNeed, padLen := frameSize, uint64(0)
		frameOff = off
		if rem < frameSize {
			totalNeed = rem + frameSize
			padLen = rem
			frameOff = 0
		}
		if b.cap-(t-h) < totalNeed {
			if journaled {
				j.ClaimSize.Store(0)
			}
			return 0, 0, ErrFull
		}
		if j != nil {
			j.ClaimPos.Store(t)
			j.ClaimSize.Store(totalNeed)
			journaled = true
		}
		if !b.hdr.Tail.CompareAndSwap(t, t+totalNeed) {
			continue
		}
		if padLen > 0 {
			atomic.StoreUint64(mpscWord0Ptr(b.dataBase, off), packMPSC(mpscStatePadding, padLen, 0))
		}
		if b.autoRecover {
			atomic.StoreUint64(mpscWord1Ptr(b.dataBase, frameOff), b.token)
		}
		atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), packMPSC(mpscStateWriting, frameSize, 0))
		if j != nil {
			j.ClaimSize.Store(0)
		}
		return frameOff, frameSize, nil
	}
}

func (b *ByteRing) tryPushMPSC(msg []byte) error {
	frameOff, frameSize, err := b.claimWriteMPSC(len(msg))
	if err != nil {
		return err
	}
	if len(msg) > 0 {
		copy(b.dataBuf[frameOff+mpscFrameHdrSize:frameOff+mpscFrameHdrSize+uint64(len(msg))], msg)
	}
	atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), packMPSC(mpscStateReady, frameSize, uint32(len(msg))))
	return nil
}

func (b *ByteRing) tryReserveMPSC(size int) (WriteReservation, error) {
	frameOff, _, err := b.claimWriteMPSC(size)
	if err != nil {
		return WriteReservation{}, err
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

// --- Consumer ---

// clearAndAdvanceMPSC zeroes a consumed frame (payload, then Word1 and Word0 atomically) and
// advances Head, journaling the operation so that a crash mid-way can be completed by the next
// consumer (settleConsumerJournal).
func (b *ByteRing) clearAndAdvanceMPSC(frameOff, frameSize, nextHead uint64) {
	if b.autoRecover {
		b.hdr.ConsClaimPos.Store(nextHead - frameSize)
		b.hdr.ConsClaimSize.Store(frameSize)
	}
	if frameSize > mpscFrameHdrSize {
		clear(b.dataBuf[frameOff+mpscFrameHdrSize : frameOff+frameSize])
	}
	atomic.StoreUint64(mpscWord1Ptr(b.dataBase, frameOff), 0)
	atomic.StoreUint64(mpscWord0Ptr(b.dataBase, frameOff), 0)
	b.hdr.Head.Store(nextHead)
	if b.autoRecover {
		b.hdr.ConsClaimSize.Store(0)
	}
}

func (b *ByteRing) nextMPSCRead() (nextHead uint64, frameOff uint64, frameSize uint64, payload []byte, err error) {
	for {
		h := b.hdr.Head.Load()
		t := b.hdr.Tail.Load()
		if int64(t-h) <= 0 {
			b.cons.rec.reset()
			return 0, 0, 0, nil, ErrEmpty
		}
		off := h & b.mask
		rem := b.cap - off
		w0 := atomic.LoadUint64(mpscWord0Ptr(b.dataBase, off))
		state, fsize, plen := unpackMPSC(w0)
		switch state {
		case mpscStatePadding:
			if fsize != rem || rem > t-h {
				return 0, 0, 0, nil, errCorruptedMPSCFrame(h, w0)
			}
			b.clearAndAdvanceMPSC(off, rem, h+rem)
			b.cons.rec.reset()
		case mpscStateSkipped:
			if !b.mpscFrameSane(off, t-h, w0) {
				return 0, 0, 0, nil, errCorruptedMPSCFrame(h, w0)
			}
			b.clearAndAdvanceMPSC(off, fsize, h+fsize)
			b.cons.rec.reset()
		case mpscStateReady:
			if !b.mpscFrameSane(off, t-h, w0) {
				return 0, 0, 0, nil, errCorruptedMPSCFrame(h, w0)
			}
			b.cons.rec.reset()
			start := off + mpscFrameHdrSize
			end := start + uint64(plen)
			return h + fsize, off, fsize, b.dataBuf[start:end:end], nil
		case mpscStateWriting:
			if !b.mpscFrameSane(off, t-h, w0) {
				return 0, 0, 0, nil, errCorruptedMPSCFrame(h, w0)
			}
			if b.autoRecover && b.cons.rec.observe(h) && b.recoverMPSCAt(off, w0, fsize) {
				continue
			}
			return 0, 0, 0, nil, ErrEmpty
		case mpscStateFree:
			// A producer won the Tail CAS but has not stored its header yet (or died doing so).
			if b.autoRecover && b.cons.rec.observe(h) && b.recoverMPSCFreeAt(h, t) {
				continue
			}
			return 0, 0, 0, nil, ErrEmpty
		default:
			return 0, 0, 0, nil, errCorruptedMPSCFrame(h, w0)
		}
	}
}

func (b *ByteRing) consMPSCReady() error {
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

func (b *ByteRing) tryPopMPSC(dst []byte) ([]byte, error) {
	if err := b.consMPSCReady(); err != nil {
		return nil, err
	}
	nextHead, frameOff, frameSize, payload, err := b.nextMPSCRead()
	if err != nil {
		return nil, err
	}
	if len(dst) < len(payload) {
		return nil, ErrBufferTooSmall
	}
	copy(dst, payload)
	b.clearAndAdvanceMPSC(frameOff, frameSize, nextHead)
	return dst[:len(payload)], nil
}

func (b *ByteRing) tryPeekMPSC() (ReadView, error) {
	if err := b.consMPSCReady(); err != nil {
		return ReadView{}, err
	}
	nextHead, _, _, payload, err := b.nextMPSCRead()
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

func (b *ByteRing) releaseReadMPSCFromView(nextHead uint64) {
	if !b.cons.busy {
		return
	}
	b.cons.busy = false
	h := b.hdr.Head.Load()
	frameOff := h & b.mask
	if int64(nextHead-h) > 0 && nextHead-h <= b.cap-frameOff {
		b.clearAndAdvanceMPSC(frameOff, nextHead-h, nextHead)
	}
}

// --- Recovery ---

// recoverMPSCAt turns a Writing frame whose owner died into a Skipped frame.
func (b *ByteRing) recoverMPSCAt(off, w0, fsize uint64) bool {
	if !b.autoRecover || b.worker == nil {
		return false
	}
	tok := atomic.LoadUint64(mpscWord1Ptr(b.dataBase, off))
	if !b.worker.isOwnerDead(tok) {
		return false
	}
	if atomic.CompareAndSwapUint64(mpscWord0Ptr(b.dataBase, off), w0, packMPSC(mpscStateSkipped, fsize, 0)) {
		b.hdr.Recovered.Add(1)
		return true
	}
	return false
}

// mpscJournalSpan returns the span of a producer journal entry that claimed the region starting
// exactly at pos (0 if the entry does not match pos). A claim whose wrap padding was already
// written and consumed matches the wrap start with the remaining frame size.
func (b *ByteRing) mpscJournalSpan(e *workerEntry, pos uint64) uint64 {
	size := e.ClaimSize.Load()
	if size == 0 {
		return 0
	}
	cp := e.ClaimPos.Load()
	if cp == pos {
		return size
	}
	if pos&b.mask == 0 {
		if pad := b.cap - (cp & b.mask); cp+pad == pos && size > pad {
			return size - pad
		}
	}
	return 0
}

// mpscSpanConsistent reports whether a candidate span starting at pos ends at Tail or at a
// plausible frame header.
func (b *ByteRing) mpscSpanConsistent(pos, span, t uint64) bool {
	end := pos + span
	if end == t {
		return true
	}
	if int64(end-t) > 0 {
		return false
	}
	off := end & b.mask
	w0 := atomic.LoadUint64(mpscWord0Ptr(b.dataBase, off))
	if state, fsize, _ := unpackMPSC(w0); state == mpscStatePadding {
		return fsize == b.cap-off
	}
	return b.mpscFrameSane(off, t-end, w0)
}

// fabricateMPSCFrom repairs the anonymous hole at pos (Word0 still Free although Tail > pos)
// left by a producer that died between its Tail CAS and its Writing header, using the producer
// journals in table. live reports whether the owner of entry s (1-based) may still be running
// (nil: everyone is dead). It returns (repaired, mustWait).
func (b *ByteRing) fabricateMPSCFrom(pos, t uint64, table []workerEntry, live func(s int) bool) (bool, bool) {
	var span uint64
	conflict := false
	for i := range table {
		sp := b.mpscJournalSpan(&table[i], pos)
		if sp == 0 {
			continue
		}
		if live != nil && live(i+1) {
			return false, true
		}
		if span == 0 {
			span = sp
		} else if sp != span {
			conflict = true
		}
	}
	if span == 0 {
		return false, false
	}
	if conflict {
		span = 0
		for i := range table {
			sp := b.mpscJournalSpan(&table[i], pos)
			if sp == 0 || sp == span || !b.mpscSpanConsistent(pos, sp, t) {
				continue
			}
			if span != 0 {
				return false, false // ambiguous
			}
			span = sp
		}
		if span == 0 {
			return false, false
		}
	}
	if int64(pos+span-t) > 0 {
		return false, false
	}
	off := pos & b.mask
	rem := b.cap - off
	frameOff, frame := off, span
	if span > rem {
		frameOff, frame = 0, span-rem
	}
	if frame < mpscFrameHdrSize || frame%16 != 0 || frame > b.cap {
		return false, false
	}
	if frameOff != off && !atomic.CompareAndSwapUint64(mpscWord0Ptr(b.dataBase, off), 0, packMPSC(mpscStatePadding, rem, 0)) {
		return false, false
	}
	if !atomic.CompareAndSwapUint64(mpscWord0Ptr(b.dataBase, frameOff), 0, packMPSC(mpscStateSkipped, frame, 0)) {
		return false, false
	}
	for i := range table {
		if b.mpscJournalSpan(&table[i], pos) != 0 {
			table[i].ClaimSize.Store(0)
		}
	}
	return true, false
}

// recoverMPSCFreeAt is called by the consumer (role holder) when Head is stuck on a Free header.
func (b *ByteRing) recoverMPSCFreeAt(h, t uint64) bool {
	w := b.worker
	if w == nil || !w.enabled {
		return false
	}
	live := func(s int) bool {
		return w.table[s-1].Token.Load() != 0 && w.isSlotAlive(s)
	}
	ok, _ := b.fabricateMPSCFrom(h, t, w.table, live)
	if ok {
		b.hdr.Recovered.Add(1)
	}
	return ok
}

// recoverOnlineMPSC walks the readable region and turns Writing frames of dead producers into
// Skipped frames. Holes at Free headers are repaired by the consumer itself (recoverMPSCFreeAt).
func (b *ByteRing) recoverOnlineMPSC() uint64 {
	if !b.autoRecover || b.worker == nil {
		return 0
	}
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	for pos := h; int64(t-pos) > 0; {
		off := pos & b.mask
		w0 := atomic.LoadUint64(mpscWord0Ptr(b.dataBase, off))
		state, fsize, _ := unpackMPSC(w0)
		if state == mpscStatePadding {
			if fsize != b.cap-off {
				return repaired
			}
			pos += fsize
			continue
		}
		if !b.mpscFrameSane(off, t-pos, w0) {
			return repaired
		}
		if state == mpscStateWriting && b.recoverMPSCAt(off, w0, fsize) {
			repaired++
		}
		pos += fsize
	}
	return repaired
}

// coldRepairMPSC repairs the ring when no live handle exists (all journals belong to dead
// processes). Valid frames are preserved; the log is truncated at the first unrecoverable header.
func (b *ByteRing) coldRepairMPSC(table []workerEntry) uint64 {
	b.settleConsumerJournal()
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	if int64(t-h) < 0 || t-h > b.cap {
		pos := max(h, t)
		b.hdr.Head.Store(pos)
		b.hdr.Tail.Store(pos)
		clear(b.dataBuf)
		return 1
	}
	pos := h
	for int64(t-pos) > 0 {
		off := pos & b.mask
		w0p := mpscWord0Ptr(b.dataBase, off)
		w0 := atomic.LoadUint64(w0p)
		state, fsize, _ := unpackMPSC(w0)
		if state == mpscStatePadding {
			if fsize != b.cap-off || fsize > t-pos {
				break
			}
			pos += fsize
			continue
		}
		if state == mpscStateFree {
			if ok, _ := b.fabricateMPSCFrom(pos, t, table, nil); ok {
				repaired++
				continue // re-read the fabricated header(s)
			}
			break
		}
		if !b.mpscFrameSane(off, t-pos, w0) {
			break
		}
		if state == mpscStateWriting {
			atomic.StoreUint64(mpscWord1Ptr(b.dataBase, off), 0)
			atomic.StoreUint64(w0p, packMPSC(mpscStateSkipped, fsize, 0))
			repaired++
		}
		pos += fsize
	}
	if pos != t {
		// Truncate the log at the first unrecoverable header (no live handle caches Tail).
		b.hdr.Tail.Store(pos)
		b.clearMPSCRange(pos, t)
		repaired++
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

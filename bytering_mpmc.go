package shm

import "sync/atomic"

// --- ByteRing MPMC Mode (runtime fixed-slot 2x-stepped Vyukov with Cancel and owner recovery) ---

func (b *ByteRing) claimWriteMPMC() (pos uint64, idx uint64, ok bool) {
	myTok := b.worker.token
	for {
		t := b.hdr.Tail.Load()
		idx = t & b.mask
		base := b.slotBase(idx)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		diff := int64(seq - 2*t)
		if diff == 0 {
			if b.hdr.Tail.CompareAndSwap(t, t+1) {
				if b.autoRecover {
					atomic.StoreUint64(slotOwnerPtr(base), myTok)
				}
				b.prodRecovery.reset()
				return t, idx, true
			}
			continue
		}
		if diff < 0 {
			if shouldProbe, timedOut := b.prodRecovery.observe(t); shouldProbe {
				if b.recoverProducerAtMPMC(t, timedOut) {
					continue
				}
			}
			return t, idx, false
		}
	}
}

func (b *ByteRing) tryPushMPMC(msg []byte) error {
	t, idx, ok := b.claimWriteMPMC()
	if !ok {
		return ErrFull
	}
	base := b.slotBase(idx)
	atomic.StoreUint32(byteSlotLenPtr(base), uint32(len(msg)))
	*byteSlotFlagsPtr(base) = 0
	if len(msg) > 0 {
		copy(byteSlotPayload(base, len(msg)), msg)
	}
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), 2*t+1)
	return nil
}

func (b *ByteRing) tryReserveMPMC(size int) (WriteReservation, error) {
	t, idx, ok := b.claimWriteMPMC()
	if !ok {
		return WriteReservation{}, ErrFull
	}
	base := b.slotBase(idx)
	return WriteReservation{
		ring: b,
		buf:  byteSlotPayload(base, size),
		pos:  t,
	}, nil
}

func (b *ByteRing) commitWriteMPMC(pos, idx uint64, n int) {
	base := b.slotBase(idx)
	atomic.StoreUint32(byteSlotLenPtr(base), uint32(n))
	*byteSlotFlagsPtr(base) = 0
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), 2*pos+1)
}

func (b *ByteRing) cancelWriteMPMC(pos, idx uint64) {
	base := b.slotBase(idx)
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), 2*pos+2)
}

func (b *ByteRing) claimReadMPMC() (pos uint64, idx uint64, ok bool) {
	myTok := b.worker.token
	for {
		h := b.hdr.Head.Load()
		idx = h & b.mask
		base := b.slotBase(idx)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		readySeq := 2*h + 1
		skipSeq := 2*h + 2
		if seq == readySeq {
			if b.hdr.Head.CompareAndSwap(h, h+1) {
				if b.autoRecover {
					atomic.StoreUint64(slotOwnerPtr(base), myTok)
				}
				b.consRecovery.reset()
				return h, idx, true
			}
			continue
		}
		if seq == skipSeq {
			if b.hdr.Head.CompareAndSwap(h, h+1) {
				atomic.StoreUint64(sp, 2*(h+b.cap))
				b.consRecovery.reset()
			}
			continue
		}
		if int64(seq-readySeq) < 0 {
			if shouldProbe, timedOut := b.consRecovery.observe(h); shouldProbe {
				if b.recoverConsumerAtMPMC(h, timedOut) {
					continue
				}
			}
			return h, idx, false
		}
	}
}

func (b *ByteRing) tryPopMPMC(dst []byte) ([]byte, error) {
	myTok := b.worker.token
	for {
		h := b.hdr.Head.Load()
		idx := h & b.mask
		base := b.slotBase(idx)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		readySeq := 2*h + 1
		skipSeq := 2*h + 2
		if seq == readySeq {
			// Atomically read message length before claiming Head so ErrBufferTooSmall avoids
			// dropping the message on single/uncontended reads while remaining -race clean.
			n := int(atomic.LoadUint32(byteSlotLenPtr(base)))
			if atomic.LoadUint64(sp) != readySeq {
				continue
			}
			if len(dst) < n {
				return nil, ErrBufferTooSmall
			}
			if !b.hdr.Head.CompareAndSwap(h, h+1) {
				continue
			}
			if b.autoRecover {
				atomic.StoreUint64(slotOwnerPtr(base), myTok)
			}
			b.consRecovery.reset()
			n = int(atomic.LoadUint32(byteSlotLenPtr(base)))
			if len(dst) < n {
				if b.autoRecover {
					atomic.StoreUint64(slotOwnerPtr(base), 0)
				}
				atomic.StoreUint64(sp, 2*(h+b.cap))
				return nil, ErrBufferTooSmall
			}
			if n > 0 {
				copy(dst, byteSlotPayload(base, n))
			}
			if b.autoRecover {
				atomic.StoreUint64(slotOwnerPtr(base), 0)
			}
			atomic.StoreUint64(sp, 2*(h+b.cap))
			return dst[:n], nil
		}
		if seq == skipSeq {
			if b.hdr.Head.CompareAndSwap(h, h+1) {
				atomic.StoreUint64(sp, 2*(h+b.cap))
				b.consRecovery.reset()
			}
			continue
		}
		if int64(seq-readySeq) < 0 {
			if shouldProbe, timedOut := b.consRecovery.observe(h); shouldProbe {
				if b.recoverConsumerAtMPMC(h, timedOut) {
					continue
				}
			}
			return nil, ErrEmpty
		}
	}
}

func (b *ByteRing) tryPeekMPMC() (ReadView, error) {
	h, idx, ok := b.claimReadMPMC()
	if !ok {
		return ReadView{}, ErrEmpty
	}
	base := b.slotBase(idx)
	n := int(atomic.LoadUint32(byteSlotLenPtr(base)))
	return ReadView{
		ring: b,
		buf:  byteSlotPayload(base, n),
		pos:  h,
	}, nil
}

func (b *ByteRing) releaseReadMPMC(pos, idx uint64) {
	base := b.slotBase(idx)
	if b.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), 2*(pos+b.cap))
}

func (b *ByteRing) recoverConsumerAtMPMC(h uint64, timedOut bool) bool {
	if !b.autoRecover || b.worker == nil {
		return false
	}
	t := b.hdr.Tail.Load()
	if h >= t {
		return false
	}
	base := b.slotBase(h & b.mask)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	if atomic.LoadUint64(sp) != 2*h {
		return false
	}
	tok := atomic.LoadUint64(op)
	dead := b.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && b.worker.hasAnyDeadWorker()) {
		return false
	}
	if atomic.LoadUint64(sp) != 2*h {
		return false
	}
	if tok != 0 && !atomic.CompareAndSwapUint64(op, tok, 0) {
		return false
	}
	if atomic.CompareAndSwapUint64(sp, 2*h, 2*h+2) {
		b.hdr.Recovered.Add(1)
		return true
	}
	return false
}

func (b *ByteRing) recoverProducerAtMPMC(t uint64, timedOut bool) bool {
	if !b.autoRecover || b.worker == nil || t < b.cap {
		return false
	}
	cPos := t - b.cap
	h := b.hdr.Head.Load()
	if cPos >= h {
		return false
	}
	base := b.slotBase(cPos & b.mask)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	seq := atomic.LoadUint64(sp)
	if seq != 2*cPos+1 && seq != 2*cPos+2 {
		return false
	}
	tok := atomic.LoadUint64(op)
	dead := b.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && b.worker.hasAnyDeadWorker()) {
		return false
	}
	if atomic.LoadUint64(sp) != seq {
		return false
	}
	if tok != 0 && !atomic.CompareAndSwapUint64(op, tok, 0) {
		return false
	}
	if atomic.CompareAndSwapUint64(sp, seq, 2*t) {
		b.hdr.Recovered.Add(1)
		return true
	}
	return false
}

func (b *ByteRing) recoverOnlineMPMC() uint64 {
	if !b.autoRecover || b.worker == nil {
		return 0
	}
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	if t > h {
		limit := t - h
		if limit > b.cap {
			limit = b.cap
		}
		for i := uint64(0); i < limit; i++ {
			pos := h + i
			base := b.slotBase(pos & b.mask)
			sp := slotSeqPtr(base)
			op := slotOwnerPtr(base)
			if atomic.LoadUint64(sp) != 2*pos {
				continue
			}
			tok := atomic.LoadUint64(op)
			if !b.worker.isOwnerDead(tok) {
				continue
			}
			if atomic.LoadUint64(sp) != 2*pos {
				continue
			}
			if !atomic.CompareAndSwapUint64(op, tok, 0) {
				continue
			}
			if atomic.CompareAndSwapUint64(sp, 2*pos, 2*pos+2) {
				repaired++
			}
		}
	}
	if t >= b.cap {
		start := t - b.cap
		for pos := start; pos < h && pos-start < b.cap; pos++ {
			base := b.slotBase(pos & b.mask)
			sp := slotSeqPtr(base)
			op := slotOwnerPtr(base)
			seq := atomic.LoadUint64(sp)
			if seq != 2*pos+1 && seq != 2*pos+2 {
				continue
			}
			tok := atomic.LoadUint64(op)
			if !b.worker.isOwnerDead(tok) {
				continue
			}
			if atomic.LoadUint64(sp) != seq {
				continue
			}
			if !atomic.CompareAndSwapUint64(op, tok, 0) {
				continue
			}
			if atomic.CompareAndSwapUint64(sp, seq, 2*(pos+b.cap)) {
				repaired++
			}
		}
	}
	if repaired > 0 {
		b.hdr.Recovered.Add(repaired)
	}
	return repaired
}

func (b *ByteRing) coldRepairMPMC() uint64 {
	var repaired uint64
	h := b.hdr.Head.Load()
	t := b.hdr.Tail.Load()
	if h > t || t-h > b.cap {
		b.hdr.Head.Store(0)
		b.hdr.Tail.Store(0)
		b.initSlots()
		return b.cap
	}
	for i := uint64(0); i < b.cap; i++ {
		pos := h + ((i - (h & b.mask)) & b.mask)
		base := b.slotBase(i)
		atomic.StoreUint64(slotOwnerPtr(base), 0)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		if pos < t {
			if seq == 2*pos+1 || seq == 2*pos+2 {
				continue
			}
			atomic.StoreUint64(sp, 2*pos+2)
			repaired++
		} else {
			if seq != 2*pos {
				atomic.StoreUint64(sp, 2*pos)
				repaired++
			}
		}
	}
	return repaired
}

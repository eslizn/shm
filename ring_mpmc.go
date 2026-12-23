package shm

import (
	"sync/atomic"
)

// --- MPMC Mode (2x-stepped Vyukov lock-free queue with safe Cancel and owner recovery) ---
// seq == 2*pos     : free for producer at pos
// seq == 2*pos + 1 : committed value ready for consumer at pos
// seq == 2*pos + 2 : skipped slot (cancelled Reserve or crash-recovered producer)

func (r *Ring[T]) claimWriteMPMC() (pos uint64, idx uint64, ok bool) {
	myTok := r.worker.token
	for {
		t := r.hdr.Tail.Load()
		idx = t & r.mask
		base := r.metaSlotBase(idx)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		diff := int64(seq - 2*t)
		if diff == 0 {
			if r.hdr.Tail.CompareAndSwap(t, t+1) {
				if r.autoRecover {
					atomic.StoreUint64(slotOwnerPtr(base), myTok)
				}
				r.prodRecovery.reset()
				return t, idx, true
			}
			continue
		}
		if diff < 0 {
			if shouldProbe, timedOut := r.prodRecovery.observe(t); shouldProbe {
				if r.recoverProducerAtMPMC(t, timedOut) {
					continue
				}
			}
			return t, idx, false
		}
		// Another producer claimed t; retry.
	}
}

func (r *Ring[T]) tryPushMPMC(v T) error {
	t, idx, ok := r.claimWriteMPMC()
	if !ok {
		return ErrFull
	}
	base := r.metaSlotBase(idx)
	*r.metaSlotValPtr(base) = v
	if r.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), 2*t+1)
	return nil
}

func (r *Ring[T]) tryPushBatchMPMC(items []T) (int, error) {
	want := uint64(len(items))
	if want > r.cap {
		want = r.cap
	}
	myTok := r.worker.token
	for {
		t := r.hdr.Tail.Load()
		var k uint64
		for k < want {
			pos := t + k
			base := r.metaSlotBase(pos & r.mask)
			seq := atomic.LoadUint64(slotSeqPtr(base))
			if seq == 2*pos {
				k++
			} else {
				break
			}
		}
		if k == 0 {
			if shouldProbe, timedOut := r.prodRecovery.observe(t); shouldProbe {
				if r.recoverProducerAtMPMC(t, timedOut) {
					continue
				}
			}
			return 0, nil
		}
		if !r.hdr.Tail.CompareAndSwap(t, t+k) {
			continue
		}
		r.prodRecovery.reset()
		if r.autoRecover {
			for i := uint64(0); i < k; i++ {
				pos := t + i
				base := r.metaSlotBase(pos & r.mask)
				atomic.StoreUint64(slotOwnerPtr(base), myTok)
			}
		}
		for i := uint64(0); i < k; i++ {
			pos := t + i
			base := r.metaSlotBase(pos & r.mask)
			*r.metaSlotValPtr(base) = items[i]
			if r.autoRecover {
				atomic.StoreUint64(slotOwnerPtr(base), 0)
			}
			atomic.StoreUint64(slotSeqPtr(base), 2*pos+1)
		}
		return int(k), nil
	}
}

func (r *Ring[T]) tryReserveMPMC() (WriteSlot[T], error) {
	t, idx, ok := r.claimWriteMPMC()
	if !ok {
		return WriteSlot[T]{}, ErrFull
	}
	base := r.metaSlotBase(idx)
	return WriteSlot[T]{
		ring: r,
		ptr:  r.metaSlotValPtr(base),
		pos:  t,
	}, nil
}

func (r *Ring[T]) claimReadMPMC() (pos uint64, idx uint64, ok bool) {
	myTok := r.worker.token
	for {
		h := r.hdr.Head.Load()
		idx = h & r.mask
		base := r.metaSlotBase(idx)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		readySeq := 2*h + 1
		skipSeq := 2*h + 2
		if seq == readySeq {
			if r.hdr.Head.CompareAndSwap(h, h+1) {
				if r.autoRecover {
					atomic.StoreUint64(slotOwnerPtr(base), myTok)
				}
				r.consRecovery.reset()
				return h, idx, true
			}
			continue
		}
		if seq == skipSeq {
			if r.hdr.Head.CompareAndSwap(h, h+1) {
				atomic.StoreUint64(sp, 2*(h+r.cap))
				r.consRecovery.reset()
			}
			continue
		}
		if int64(seq-readySeq) < 0 {
			if shouldProbe, timedOut := r.consRecovery.observe(h); shouldProbe {
				if r.recoverConsumerAtMPMC(h, timedOut) {
					continue
				}
			}
			return h, idx, false
		}
		// Another consumer claimed h; retry.
	}
}

func (r *Ring[T]) tryPopMPMC() (T, error) {
	var zero T
	h, idx, ok := r.claimReadMPMC()
	if !ok {
		return zero, ErrEmpty
	}
	base := r.metaSlotBase(idx)
	v := *r.metaSlotValPtr(base)
	if r.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), 2*(h+r.cap))
	return v, nil
}

func (r *Ring[T]) tryPopBatchMPMC(dst []T) (int, error) {
	want := uint64(len(dst))
	if want > r.cap {
		want = r.cap
	}
	myTok := r.worker.token
	for {
		h := r.hdr.Head.Load()
		var k uint64
		sawSkip := false
		for k < want {
			pos := h + k
			base := r.metaSlotBase(pos & r.mask)
			seq := atomic.LoadUint64(slotSeqPtr(base))
			if seq == 2*pos+1 {
				k++
			} else if k == 0 && seq == 2*pos+2 {
				sawSkip = true
				break
			} else {
				break
			}
		}
		if sawSkip {
			base := r.metaSlotBase(h & r.mask)
			if r.hdr.Head.CompareAndSwap(h, h+1) {
				atomic.StoreUint64(slotSeqPtr(base), 2*(h+r.cap))
				r.consRecovery.reset()
			}
			continue
		}
		if k == 0 {
			if shouldProbe, timedOut := r.consRecovery.observe(h); shouldProbe {
				if r.recoverConsumerAtMPMC(h, timedOut) {
					continue
				}
			}
			return 0, nil
		}
		if !r.hdr.Head.CompareAndSwap(h, h+k) {
			continue
		}
		r.consRecovery.reset()
		if r.autoRecover {
			for i := uint64(0); i < k; i++ {
				pos := h + i
				base := r.metaSlotBase(pos & r.mask)
				atomic.StoreUint64(slotOwnerPtr(base), myTok)
			}
		}
		for i := uint64(0); i < k; i++ {
			pos := h + i
			base := r.metaSlotBase(pos & r.mask)
			dst[i] = *r.metaSlotValPtr(base)
			if r.autoRecover {
				atomic.StoreUint64(slotOwnerPtr(base), 0)
			}
			atomic.StoreUint64(slotSeqPtr(base), 2*(pos+r.cap))
		}
		return int(k), nil
	}
}

func (r *Ring[T]) tryPeekMPMC() (ReadSlot[T], error) {
	h, idx, ok := r.claimReadMPMC()
	if !ok {
		return ReadSlot[T]{}, ErrEmpty
	}
	base := r.metaSlotBase(idx)
	return ReadSlot[T]{
		ring: r,
		ptr:  r.metaSlotValPtr(base),
		pos:  h,
	}, nil
}

func (r *Ring[T]) recoverConsumerAtMPMC(h uint64, timedOut bool) bool {
	if !r.autoRecover || r.worker == nil {
		return false
	}
	t := r.hdr.Tail.Load()
	if h >= t {
		return false
	}
	base := r.metaSlotBase(h & r.mask)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	seq := atomic.LoadUint64(sp)
	if seq != 2*h {
		return false
	}
	tok := atomic.LoadUint64(op)
	dead := r.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && r.worker.hasAnyDeadWorker()) {
		return false
	}
	if atomic.LoadUint64(sp) != 2*h {
		return false
	}
	if tok != 0 && !atomic.CompareAndSwapUint64(op, tok, 0) {
		return false
	}
	if atomic.CompareAndSwapUint64(sp, 2*h, 2*h+2) {
		r.hdr.Recovered.Add(1)
		return true
	}
	return false
}

func (r *Ring[T]) recoverProducerAtMPMC(t uint64, timedOut bool) bool {
	if !r.autoRecover || r.worker == nil || t < r.cap {
		return false
	}
	cPos := t - r.cap
	h := r.hdr.Head.Load()
	if cPos >= h {
		// Slot is legitimately occupied by an unread item.
		return false
	}
	base := r.metaSlotBase(cPos & r.mask)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	seq := atomic.LoadUint64(sp)
	if seq != 2*cPos+1 && seq != 2*cPos+2 {
		return false
	}
	tok := atomic.LoadUint64(op)
	dead := r.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && r.worker.hasAnyDeadWorker()) {
		return false
	}
	if atomic.LoadUint64(sp) != seq {
		return false
	}
	if tok != 0 && !atomic.CompareAndSwapUint64(op, tok, 0) {
		return false
	}
	if atomic.CompareAndSwapUint64(sp, seq, 2*t) {
		r.hdr.Recovered.Add(1)
		return true
	}
	return false
}

func (r *Ring[T]) recoverOnlineMPMC() uint64 {
	if !r.autoRecover || r.worker == nil {
		return 0
	}
	var repaired uint64
	h := r.hdr.Head.Load()
	t := r.hdr.Tail.Load()

	// Recover dead producers in [h, t).
	if t > h {
		limit := t - h
		if limit > r.cap {
			limit = r.cap
		}
		for i := uint64(0); i < limit; i++ {
			pos := h + i
			base := r.metaSlotBase(pos & r.mask)
			sp := slotSeqPtr(base)
			op := slotOwnerPtr(base)
			if atomic.LoadUint64(sp) != 2*pos {
				continue
			}
			tok := atomic.LoadUint64(op)
			if !r.worker.isOwnerDead(tok) {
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

	// Recover dead consumers in [t - cap, h).
	if t >= r.cap {
		start := t - r.cap
		for pos := start; pos < h && pos-start < r.cap; pos++ {
			base := r.metaSlotBase(pos & r.mask)
			sp := slotSeqPtr(base)
			op := slotOwnerPtr(base)
			seq := atomic.LoadUint64(sp)
			if seq != 2*pos+1 && seq != 2*pos+2 {
				continue
			}
			tok := atomic.LoadUint64(op)
			if !r.worker.isOwnerDead(tok) {
				continue
			}
			if atomic.LoadUint64(sp) != seq {
				continue
			}
			if !atomic.CompareAndSwapUint64(op, tok, 0) {
				continue
			}
			if atomic.CompareAndSwapUint64(sp, seq, 2*(pos+r.cap)) {
				repaired++
			}
		}
	}

	if repaired > 0 {
		r.hdr.Recovered.Add(repaired)
	}
	return repaired
}

func (r *Ring[T]) coldRepairMPMC() uint64 {
	var repaired uint64
	h := r.hdr.Head.Load()
	t := r.hdr.Tail.Load()
	if h > t || t-h > r.cap {
		r.hdr.Head.Store(0)
		r.hdr.Tail.Store(0)
		r.initSlots()
		return r.cap
	}
	for i := uint64(0); i < r.cap; i++ {
		pos := h + ((i - (h & r.mask)) & r.mask)
		base := r.metaSlotBase(i)
		atomic.StoreUint64(slotOwnerPtr(base), 0)
		sp := slotSeqPtr(base)
		seq := atomic.LoadUint64(sp)
		if pos < t {
			// Active unread/in-flight slot.
			if seq == 2*pos+1 || seq == 2*pos+2 {
				continue
			}
			atomic.StoreUint64(sp, 2*pos+2)
			repaired++
		} else {
			// Empty slot awaiting future producer.
			if seq != 2*pos {
				atomic.StoreUint64(sp, 2*pos)
				repaired++
			}
		}
	}
	return repaired
}

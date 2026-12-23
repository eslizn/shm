package shm

import (
	"sync/atomic"
	"unsafe"
)

// --- SPSC Normal Mode (wait-free, local cursor caching, zero per-slot metadata) ---

func (r *Ring[T]) normalSlotPtr(idx uint64) *T {
	return (*T)(unsafe.Add(r.dataBase, int(idx*r.slotStride)))
}

func (r *Ring[T]) tryPushSPSCNormal(v T) error {
	if r.reserved {
		return ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	if t-r.cachedHead >= r.cap {
		r.cachedHead = r.hdr.Head.Load()
		if t-r.cachedHead >= r.cap {
			return ErrFull
		}
	}
	*r.normalSlotPtr(t & r.mask) = v
	r.hdr.Tail.Store(t + 1)
	return nil
}

func (r *Ring[T]) tryPopSPSCNormal() (T, error) {
	var zero T
	if r.pinned {
		return zero, ErrAlreadyPinned
	}
	h := r.hdr.Head.Load()
	if r.cachedTail-h == 0 {
		r.cachedTail = r.hdr.Tail.Load()
		if r.cachedTail-h == 0 {
			return zero, ErrEmpty
		}
	}
	v := *r.normalSlotPtr(h & r.mask)
	r.hdr.Head.Store(h + 1)
	return v, nil
}

func (r *Ring[T]) tryPushBatchSPSCNormal(items []T) (int, error) {
	if r.reserved {
		return 0, ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	n := uint64(len(items))
	avail := r.cap - (t - r.cachedHead)
	if avail < n {
		r.cachedHead = r.hdr.Head.Load()
		avail = r.cap - (t - r.cachedHead)
		if avail == 0 {
			return 0, nil
		}
	}
	if n > avail {
		n = avail
	}
	idx := t & r.mask
	if !r.paddedSlots {
		ringSlice := unsafe.Slice((*T)(r.dataBase), r.cap)
		first := r.cap - idx
		if first >= n {
			copy(ringSlice[idx:idx+n], items[:n])
		} else {
			copy(ringSlice[idx:], items[:first])
			copy(ringSlice[:n-first], items[first:n])
		}
	} else {
		for i := uint64(0); i < n; i++ {
			*r.normalSlotPtr((idx + i) & r.mask) = items[i]
		}
	}
	r.hdr.Tail.Store(t + n)
	return int(n), nil
}

func (r *Ring[T]) tryPopBatchSPSCNormal(dst []T) (int, error) {
	if r.pinned {
		return 0, ErrAlreadyPinned
	}
	h := r.hdr.Head.Load()
	n := uint64(len(dst))
	avail := r.cachedTail - h
	if avail < n {
		r.cachedTail = r.hdr.Tail.Load()
		avail = r.cachedTail - h
		if avail == 0 {
			return 0, nil
		}
	}
	if n > avail {
		n = avail
	}
	idx := h & r.mask
	if !r.paddedSlots {
		ringSlice := unsafe.Slice((*T)(r.dataBase), r.cap)
		first := r.cap - idx
		if first >= n {
			copy(dst[:n], ringSlice[idx:idx+n])
		} else {
			copy(dst[:first], ringSlice[idx:])
			copy(dst[first:n], ringSlice[:n-first])
		}
	} else {
		for i := uint64(0); i < n; i++ {
			dst[i] = *r.normalSlotPtr((idx + i) & r.mask)
		}
	}
	r.hdr.Head.Store(h + n)
	return int(n), nil
}

func (r *Ring[T]) tryReserveSPSCNormal() (WriteSlot[T], error) {
	if r.reserved {
		return WriteSlot[T]{}, ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	if t-r.cachedHead >= r.cap {
		r.cachedHead = r.hdr.Head.Load()
		if t-r.cachedHead >= r.cap {
			return WriteSlot[T]{}, ErrFull
		}
	}
	r.reserved = true
	return WriteSlot[T]{
		ring: r,
		ptr:  r.normalSlotPtr(t & r.mask),
		pos:  t,
	}, nil
}

func (r *Ring[T]) tryPeekSPSCNormal() (ReadSlot[T], error) {
	if r.pinned {
		return ReadSlot[T]{}, ErrAlreadyPinned
	}
	h := r.hdr.Head.Load()
	if r.cachedTail-h == 0 {
		r.cachedTail = r.hdr.Tail.Load()
		if r.cachedTail-h == 0 {
			return ReadSlot[T]{}, ErrEmpty
		}
	}
	r.pinned = true
	return ReadSlot[T]{
		ring: r,
		ptr:  r.normalSlotPtr(h & r.mask),
		pos:  h,
	}, nil
}

// --- SPSC Overwrite Mode (62-bit monotonic seq = pos*4 + state, owner token, -race safe) ---

func (r *Ring[T]) metaSlotBase(idx uint64) unsafe.Pointer {
	return unsafe.Add(r.dataBase, int(idx*r.slotStride))
}

func (r *Ring[T]) metaSlotValPtr(base unsafe.Pointer) *T {
	return (*T)(unsafe.Add(base, int(r.slotValOff)))
}

func (r *Ring[T]) claimWriteSPSCOverwrite() (pos uint64, idx uint64, evicted bool, err error) {
	if r.reserved {
		return 0, 0, false, ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	idx = t & r.mask
	base := r.metaSlotBase(idx)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	myTok := r.worker.token

	for spins := 0; spins < 8; spins++ {
		h := r.hdr.Head.Load()
		seq := atomic.LoadUint64(sp)
		if t-h < r.cap {
			if seq == t*4+slotStateFree {
				if r.autoRecover {
					atomic.StoreUint64(op, myTok)
				}
				r.prodRecovery.reset()
				return t, idx, false, nil
			}
			// Slot may be stranded by a dead consumer/producer; only probe after CheckThreshold stalls.
			if shouldProbe, timedOut := r.prodRecovery.observe(t); shouldProbe {
				if r.recoverOverwriteAt(t, timedOut) > 0 {
					continue
				}
			}
			return 0, 0, false, ErrSlotPinned
		}

		// Queue is full: t == h + cap, so physical slot (h & mask) == (t & mask).
		if atomic.CompareAndSwapUint64(sp, h*4+slotStateReady, h*4+slotStateEvicting) {
			if r.autoRecover {
				atomic.StoreUint64(op, myTok)
			}
			r.hdr.Head.CompareAndSwap(h, h+1)
			r.hdr.Dropped.Add(1)
			r.prodRecovery.reset()
			return t, idx, true, nil
		}
		// Could be transient Reading/Free store from live consumer; retry briefly.
	}

	if shouldProbe, timedOut := r.prodRecovery.observe(t); shouldProbe {
		if r.recoverOverwriteAt(t, timedOut) > 0 {
			// Retry once after successful recovery.
			h := r.hdr.Head.Load()
			seq := atomic.LoadUint64(sp)
			if t-h < r.cap && seq == t*4+slotStateFree {
				if r.autoRecover {
					atomic.StoreUint64(op, myTok)
				}
				r.prodRecovery.reset()
				return t, idx, false, nil
			}
		}
	}
	return 0, 0, false, ErrSlotPinned
}

func (r *Ring[T]) tryPushSPSCOverwrite(v T) error {
	t, idx, _, err := r.claimWriteSPSCOverwrite()
	if err != nil {
		return err
	}
	base := r.metaSlotBase(idx)
	*r.metaSlotValPtr(base) = v
	if r.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), t*4+slotStateReady)
	r.hdr.Tail.Store(t + 1)
	return nil
}

func (r *Ring[T]) tryPushBatchSPSCOverwrite(items []T) (int, error) {
	if r.reserved {
		return 0, ErrAlreadyReserved
	}
	written := 0
	for i := range items {
		if err := r.tryPushSPSCOverwrite(items[i]); err != nil {
			if written == 0 {
				return 0, err
			}
			return written, nil
		}
		written++
	}
	return written, nil
}

func (r *Ring[T]) tryReserveSPSCOverwrite() (WriteSlot[T], error) {
	t, idx, _, err := r.claimWriteSPSCOverwrite()
	if err != nil {
		return WriteSlot[T]{}, err
	}
	base := r.metaSlotBase(idx)
	r.reserved = true
	return WriteSlot[T]{
		ring: r,
		ptr:  r.metaSlotValPtr(base),
		pos:  t,
	}, nil
}

func (r *Ring[T]) claimReadSPSCOverwrite() (pos uint64, idx uint64, err error) {
	if r.pinned {
		return 0, 0, ErrAlreadyPinned
	}
	myTok := r.worker.token
	for spins := 0; spins < 8; spins++ {
		h := r.hdr.Head.Load()
		t := r.hdr.Tail.Load()
		if h >= t {
			r.consRecovery.reset()
			return 0, 0, ErrEmpty
		}
		idx = h & r.mask
		base := r.metaSlotBase(idx)
		sp := slotSeqPtr(base)
		op := slotOwnerPtr(base)
		seq := atomic.LoadUint64(sp)
		if seq == h*4+slotStateReady {
			if atomic.CompareAndSwapUint64(sp, h*4+slotStateReady, h*4+slotStateReading) {
				if r.autoRecover {
					atomic.StoreUint64(op, myTok)
				}
				r.consRecovery.reset()
				return h, idx, nil
			}
			continue
		}
		// Producer may be concurrently evicting h, or a previous consumer crashed mid-Reading.
		if seq == h*4+slotStateEvicting || seq == h*4+slotStateReading {
			if shouldProbe, timedOut := r.consRecovery.observe(h); shouldProbe {
				if r.recoverOverwriteAt(h+r.cap, timedOut) > 0 {
					continue
				}
			}
		}
	}
	return 0, 0, ErrEmpty
}

func (r *Ring[T]) tryPopSPSCOverwrite() (T, error) {
	var zero T
	h, idx, err := r.claimReadSPSCOverwrite()
	if err != nil {
		return zero, err
	}
	base := r.metaSlotBase(idx)
	v := *r.metaSlotValPtr(base)
	// Strict ordering: advance Head BEFORE releasing slot.seq to guarantee tail - head <= cap.
	r.hdr.Head.CompareAndSwap(h, h+1)
	if r.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
	atomic.StoreUint64(slotSeqPtr(base), (h+r.cap)*4+slotStateFree)
	return v, nil
}

func (r *Ring[T]) tryPopBatchSPSCOverwrite(dst []T) (int, error) {
	if r.pinned {
		return 0, ErrAlreadyPinned
	}
	read := 0
	for i := range dst {
		v, err := r.tryPopSPSCOverwrite()
		if err != nil {
			if read == 0 {
				return 0, nil
			}
			return read, nil
		}
		dst[i] = v
		read++
	}
	return read, nil
}

func (r *Ring[T]) tryPeekSPSCOverwrite() (ReadSlot[T], error) {
	h, idx, err := r.claimReadSPSCOverwrite()
	if err != nil {
		return ReadSlot[T]{}, err
	}
	base := r.metaSlotBase(idx)
	r.pinned = true
	return ReadSlot[T]{
		ring: r,
		ptr:  r.metaSlotValPtr(base),
		pos:  h,
	}, nil
}

func (r *Ring[T]) recoverOverwriteAt(writePos uint64, timedOut bool) uint64 {
	if !r.autoRecover || r.worker == nil {
		return 0
	}
	base := r.metaSlotBase(writePos & r.mask)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	seq := atomic.LoadUint64(sp)
	state := seq & 3
	if state != slotStateReading && state != slotStateEvicting {
		return 0
	}
	oldPos := seq >> 2
	if oldPos+r.cap != writePos {
		return 0
	}
	tok := atomic.LoadUint64(op)
	dead := r.worker.isOwnerDead(tok)
	if !dead && !(timedOut && tok == 0 && r.worker.hasAnyDeadWorker()) {
		return 0
	}
	if atomic.LoadUint64(sp) != seq {
		return 0
	}
	if tok != 0 && !atomic.CompareAndSwapUint64(op, tok, 0) {
		return 0
	}
	r.hdr.Head.CompareAndSwap(oldPos, oldPos+1)
	if atomic.CompareAndSwapUint64(sp, seq, writePos*4+slotStateFree) {
		r.hdr.Recovered.Add(1)
		return 1
	}
	return 0
}

func (r *Ring[T]) recoverOnlineSPSCOverwrite() uint64 {
	if !r.autoRecover || r.worker == nil {
		return 0
	}
	var repaired uint64
	t := r.hdr.Tail.Load()
	h := r.hdr.Head.Load()
	for i := uint64(0); i < r.cap; i++ {
		base := r.metaSlotBase(i)
		sp := slotSeqPtr(base)
		op := slotOwnerPtr(base)
		seq := atomic.LoadUint64(sp)
		state := seq & 3
		if state != slotStateReading && state != slotStateEvicting {
			continue
		}
		tok := atomic.LoadUint64(op)
		if !r.worker.isOwnerDead(tok) {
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
			r.hdr.Head.CompareAndSwap(oldPos, oldPos+1)
		}
		target := (oldPos + r.cap) * 4
		if atomic.CompareAndSwapUint64(sp, seq, target+slotStateFree) {
			repaired++
		}
	}
	if repaired > 0 {
		r.hdr.Recovered.Add(repaired)
	}
	return repaired
}

func (r *Ring[T]) coldRepairSPSCOverwrite() uint64 {
	var repaired uint64
	h := r.hdr.Head.Load()
	t := r.hdr.Tail.Load()
	if h > t || t-h > r.cap {
		r.hdr.Head.Store(0)
		r.hdr.Tail.Store(0)
		r.initSlots()
		return r.cap
	}
	// Advance head past leading stranded slot(s).
	for h < t {
		idx := h & r.mask
		base := r.metaSlotBase(idx)
		seq := atomic.LoadUint64(slotSeqPtr(base))
		if seq == h*4+slotStateReady {
			break
		}
		atomic.StoreUint64(slotOwnerPtr(base), 0)
		atomic.StoreUint64(slotSeqPtr(base), (h+r.cap)*4+slotStateFree)
		h++
		repaired++
	}
	// Verify no interior slot in [h, t) is corrupted; never fabricate Ready over uninitialized data.
	for pos := h; pos < t; pos++ {
		base := r.metaSlotBase(pos & r.mask)
		if atomic.LoadUint64(slotSeqPtr(base)) != pos*4+slotStateReady {
			r.hdr.Head.Store(0)
			r.hdr.Tail.Store(0)
			r.initSlots()
			return repaired + r.cap
		}
	}
	r.hdr.Head.Store(h)

	for i := uint64(0); i < r.cap; i++ {
		pos := h + ((i - (h & r.mask)) & r.mask)
		base := r.metaSlotBase(i)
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

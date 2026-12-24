package shm

import (
	"unsafe"
)

// --- SPSC Normal Mode (wait-free, local cursor caching, zero per-slot metadata) ---
//
// Cursors are monotonic; emptiness is tested with signed differences so that cursor caches stay
// valid across Reset (which moves Head forward to Tail) and role takeovers.

func (r *Ring[T]) normalSlotPtr(idx uint64) *T {
	return (*T)(unsafe.Add(r.dataBase, int(idx*r.slotStride)))
}

// prodFree returns the free slot count at Tail t, refreshing the cached Head if needed.
func (r *Ring[T]) prodFree(t, need uint64) uint64 {
	free := r.cap - (t - r.prod.cached)
	if free < need || free > r.cap {
		r.prod.cached = r.hdr.Head.Load()
		free = r.cap - (t - r.prod.cached)
		if free > r.cap {
			return 0
		}
	}
	return free
}

// consAvail returns the readable element count at Head h, refreshing the cached Tail if needed.
func (r *Ring[T]) consAvail(h, need uint64) uint64 {
	d := int64(r.cons.cached - h)
	if d < int64(need) {
		r.cons.cached = r.hdr.Tail.Load()
		d = int64(r.cons.cached - h)
	}
	if d <= 0 {
		return 0
	}
	return min(uint64(d), r.cap)
}

func (r *Ring[T]) tryPushSPSCNormal(v T) error {
	if !r.prod.role {
		if err := r.ensureProd(); err != nil {
			return err
		}
	}
	if r.prod.busy {
		return ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	if r.prodFree(t, 1) == 0 {
		return ErrFull
	}
	*r.normalSlotPtr(t & r.mask) = v
	r.hdr.Tail.Store(t + 1)
	return nil
}

func (r *Ring[T]) tryPopSPSCNormal(v *T) error {
	if !r.cons.role {
		if err := r.ensureCons(); err != nil {
			return err
		}
	}
	if r.cons.busy {
		return ErrAlreadyPinned
	}
	h := r.hdr.Head.Load()
	if r.consAvail(h, 1) == 0 {
		return ErrEmpty
	}
	*v = *r.normalSlotPtr(h & r.mask)
	r.hdr.Head.Store(h + 1)
	return nil
}

func (r *Ring[T]) tryPushBatchSPSCNormal(items []T) (int, error) {
	if err := r.ensureProd(); err != nil {
		return 0, err
	}
	if r.prod.busy {
		return 0, ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	n := uint64(len(items))
	avail := r.prodFree(t, n)
	if avail == 0 {
		return 0, nil
	}
	n = min(n, avail)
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
	if err := r.ensureCons(); err != nil {
		return 0, err
	}
	if r.cons.busy {
		return 0, ErrAlreadyPinned
	}
	h := r.hdr.Head.Load()
	n := uint64(len(dst))
	avail := r.consAvail(h, n)
	if avail == 0 {
		return 0, nil
	}
	n = min(n, avail)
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
	if err := r.ensureProd(); err != nil {
		return WriteSlot[T]{}, err
	}
	if r.prod.busy {
		return WriteSlot[T]{}, ErrAlreadyReserved
	}
	t := r.hdr.Tail.Load()
	if r.prodFree(t, 1) == 0 {
		return WriteSlot[T]{}, ErrFull
	}
	r.prod.busy = true
	return WriteSlot[T]{
		ring: r,
		ptr:  r.normalSlotPtr(t & r.mask),
		pos:  t,
	}, nil
}

func (r *Ring[T]) tryPeekSPSCNormal() (ReadSlot[T], error) {
	if err := r.ensureCons(); err != nil {
		return ReadSlot[T]{}, err
	}
	if r.cons.busy {
		return ReadSlot[T]{}, ErrAlreadyPinned
	}
	h := r.hdr.Head.Load()
	if r.consAvail(h, 1) == 0 {
		return ReadSlot[T]{}, ErrEmpty
	}
	r.cons.busy = true
	return ReadSlot[T]{
		ring: r,
		ptr:  r.normalSlotPtr(h & r.mask),
		pos:  h,
	}, nil
}

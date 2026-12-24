package shm

// --- Ring[T] fixed-slot modes: MPMC and SPSC+Overwrite (payload handling on top of ringCore) ---

//go:noinline
func (r *Ring[T]) tryPushSlow(v T) error {
	if r.mode == ModeMPMC {
		t, base, err := r.claimWriteMPMC(&r.prod)
		if err != nil {
			return err
		}
		*r.valPtr(base) = v
		r.commitMPMC(t, base)
		return nil
	}
	return r.pushOW(v)
}

func (r *Ring[T]) pushOW(v T) error {
	if err := r.ensureProd(); err != nil {
		return err
	}
	if r.prod.busy {
		return ErrAlreadyReserved
	}
	t, base, err := r.claimWriteOW(&r.prod)
	if err != nil {
		return err
	}
	*r.valPtr(base) = v
	r.commitOW(t, base)
	return nil
}

//go:noinline
func (r *Ring[T]) tryPopSlow(v *T) error {
	if r.mode == ModeMPMC {
		h, base, err := r.claimReadMPMC(&r.cons, -1)
		if err != nil {
			return err
		}
		*v = *r.valPtr(base)
		r.releaseMPMC(h, base)
		return nil
	}
	return r.popOW(v)
}

func (r *Ring[T]) popOW(v *T) error {
	if err := r.ensureCons(); err != nil {
		return err
	}
	if r.cons.busy {
		return ErrAlreadyPinned
	}
	h, base, err := r.claimReadOW(&r.cons, -1)
	if err != nil {
		return err
	}
	*v = *r.valPtr(base)
	r.releaseOW(h, base)
	return nil
}

func (r *Ring[T]) tryPushBatchMPMC(items []T) (int, error) {
	t, k := r.claimWriteBatchMPMC(min(uint64(len(items)), r.cap))
	if k == 0 {
		if err := r.tryPushSlow(items[0]); err != nil {
			return 0, nil
		}
		return 1, nil
	}
	for i := uint64(0); i < k; i++ {
		base := r.slotBase((t + i) & r.mask)
		*r.valPtr(base) = items[i]
		r.commitMPMC(t+i, base)
	}
	return int(k), nil
}

func (r *Ring[T]) tryPopBatchMPMC(dst []T) (int, error) {
	h, k := r.claimReadBatchMPMC(min(uint64(len(dst)), r.cap))
	if k == 0 {
		if err := r.tryPopSlow(&dst[0]); err != nil {
			return 0, nil
		}
		return 1, nil
	}
	for i := uint64(0); i < k; i++ {
		base := r.slotBase((h + i) & r.mask)
		dst[i] = *r.valPtr(base)
		r.releaseMPMC(h+i, base)
	}
	return int(k), nil
}

// tryPushBatchOW publishes items one by one: each element advances Tail individually so that
// crash recovery always sees a consistent prefix.
func (r *Ring[T]) tryPushBatchOW(items []T) (int, error) {
	written := 0
	for i := range items {
		if err := r.pushOW(items[i]); err != nil {
			if written == 0 {
				return 0, err
			}
			break
		}
		written++
	}
	return written, nil
}

func (r *Ring[T]) tryPopBatchOW(dst []T) (int, error) {
	read := 0
	for i := range dst {
		if err := r.popOW(&dst[i]); err != nil {
			if read == 0 && err != ErrEmpty {
				return 0, err
			}
			break
		}
		read++
	}
	return read, nil
}

//go:noinline
func (r *Ring[T]) tryReserveSlow() (WriteSlot[T], error) {
	var t uint64
	var err error
	var base = r.dataBase
	if r.mode == ModeMPMC {
		t, base, err = r.claimWriteMPMC(&r.prod)
	} else {
		if err = r.ensureProd(); err != nil {
			return WriteSlot[T]{}, err
		}
		if r.prod.busy {
			return WriteSlot[T]{}, ErrAlreadyReserved
		}
		t, base, err = r.claimWriteOW(&r.prod)
		if err == nil {
			r.prod.busy = true
		}
	}
	if err != nil {
		return WriteSlot[T]{}, err
	}
	return WriteSlot[T]{ring: r, ptr: r.valPtr(base), pos: t}, nil
}

//go:noinline
func (r *Ring[T]) tryPeekSlow() (ReadSlot[T], error) {
	var h uint64
	var err error
	var base = r.dataBase
	if r.mode == ModeMPMC {
		h, base, err = r.claimReadMPMC(&r.cons, -1)
	} else {
		if err = r.ensureCons(); err != nil {
			return ReadSlot[T]{}, err
		}
		if r.cons.busy {
			return ReadSlot[T]{}, ErrAlreadyPinned
		}
		h, base, err = r.claimReadOW(&r.cons, -1)
		if err == nil {
			r.cons.busy = true
		}
	}
	if err != nil {
		return ReadSlot[T]{}, err
	}
	return ReadSlot[T]{ring: r, ptr: r.valPtr(base), pos: h}, nil
}

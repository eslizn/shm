package shm

import "unsafe"

// --- ByteRing fixed-slot modes: MPMC and SPSC+Overwrite (payload handling on top of ringCore) ---
//
// Slot layout: seq (+0), owner (+8), payload length (+16), flags (+20), payload (+24).

func (b *ByteRing) writeByteSlot(base unsafe.Pointer, msg []byte) {
	setByteSlotLen(base, len(msg))
	if len(msg) > 0 {
		copy(byteSlotPayload(base, len(msg)), msg)
	}
}

// readByteSlotLen returns the stored payload length of a claimed slot, or an error if it is
// corrupted (exceeds MaxMessageSize).
func (b *ByteRing) readByteSlotLen(base unsafe.Pointer) (int, error) {
	n := byteSlotLen(base)
	if n > b.maxMsgSize {
		return 0, errCorruptedLen(n, b.maxMsgSize)
	}
	return n, nil
}

// --- MPMC ---

func (b *ByteRing) tryPushMPMC(msg []byte) error {
	t, base, err := b.claimWriteMPMC(&b.prod)
	if err != nil {
		return err
	}
	b.writeByteSlot(base, msg)
	b.commitMPMC(t, base)
	return nil
}

func (b *ByteRing) tryReserveMPMC(size int) (WriteReservation, error) {
	t, base, err := b.claimWriteMPMC(&b.prod)
	if err != nil {
		return WriteReservation{}, err
	}
	return WriteReservation{ring: b, buf: byteSlotPayload(base, size), pos: t}, nil
}

func (b *ByteRing) tryPopMPMC(dst []byte) ([]byte, error) {
	h, base, err := b.claimReadMPMC(&b.cons, len(dst))
	if err != nil {
		return nil, err
	}
	n, err := b.readByteSlotLen(base)
	if err != nil {
		b.releaseMPMC(h, base)
		return nil, err
	}
	copy(dst, byteSlotPayload(base, n))
	b.releaseMPMC(h, base)
	return dst[:n], nil
}

func (b *ByteRing) tryPeekMPMC() (ReadView, error) {
	h, base, err := b.claimReadMPMC(&b.cons, -1)
	if err != nil {
		return ReadView{}, err
	}
	n, err := b.readByteSlotLen(base)
	if err != nil {
		b.releaseMPMC(h, base)
		return ReadView{}, err
	}
	return ReadView{ring: b, buf: byteSlotPayload(base, n), pos: h}, nil
}

// --- SPSC + Overwrite ---

func (b *ByteRing) prodOWReady() error {
	if err := b.ensureProd(); err != nil {
		return err
	}
	if b.prod.busy {
		return ErrAlreadyReserved
	}
	return nil
}

func (b *ByteRing) consOWReady() error {
	if err := b.ensureCons(); err != nil {
		return err
	}
	if b.cons.busy {
		return ErrAlreadyPinned
	}
	return nil
}

func (b *ByteRing) tryPushSPSCOverwrite(msg []byte) error {
	if err := b.prodOWReady(); err != nil {
		return err
	}
	t, base, err := b.claimWriteOW(&b.prod)
	if err != nil {
		return err
	}
	b.writeByteSlot(base, msg)
	b.commitOW(t, base)
	return nil
}

func (b *ByteRing) tryReserveSPSCOverwrite(size int) (WriteReservation, error) {
	if err := b.prodOWReady(); err != nil {
		return WriteReservation{}, err
	}
	t, base, err := b.claimWriteOW(&b.prod)
	if err != nil {
		return WriteReservation{}, err
	}
	b.prod.busy = true
	return WriteReservation{ring: b, buf: byteSlotPayload(base, size), pos: t}, nil
}

func (b *ByteRing) tryPopSPSCOverwrite(dst []byte) ([]byte, error) {
	if err := b.consOWReady(); err != nil {
		return nil, err
	}
	h, base, err := b.claimReadOW(&b.cons, len(dst))
	if err != nil {
		return nil, err
	}
	n, err := b.readByteSlotLen(base)
	if err != nil {
		b.releaseOW(h, base)
		return nil, err
	}
	copy(dst, byteSlotPayload(base, n))
	b.releaseOW(h, base)
	return dst[:n], nil
}

func (b *ByteRing) tryPeekSPSCOverwrite() (ReadView, error) {
	if err := b.consOWReady(); err != nil {
		return ReadView{}, err
	}
	h, base, err := b.claimReadOW(&b.cons, -1)
	if err != nil {
		return ReadView{}, err
	}
	n, err := b.readByteSlotLen(base)
	if err != nil {
		b.releaseOW(h, base)
		return ReadView{}, err
	}
	b.cons.busy = true
	return ReadView{ring: b, buf: byteSlotPayload(base, n), pos: h}, nil
}

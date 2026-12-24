package shm

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"unsafe"
)

const (
	// ownerSpinYield is the number of failed slot-owner acquisitions before yielding.
	ownerSpinYield = 16
	// ownerSpinLimit bounds slot-owner contention spinning before an operation gives up.
	ownerSpinLimit = 128
	// noRecoverToken is the slot owner token used when crash recovery is disabled.
	noRecoverToken = ^uint64(0)
)

// ringSideData is the per-direction (producer / consumer) local state of a handle.
type ringSideData struct {
	active atomic.Int64 // in-flight operations on this side (Close defers unmapping until 0)
	cached uint64       // SPSC: cached opposite cursor (Head for producer, Tail for consumer)
	busy   bool         // SPSC/MPSC-consumer: outstanding reservation (producer) or view (consumer)
	role   bool         // role (SPSC producer/consumer, MPSC consumer) is held by this handle
	rec    recoveryTracker
}

// ringSide pads ringSideData to whole cache lines so producer and consumer goroutines sharing
// one handle do not false-share.
type ringSide struct {
	ringSideData
	_ [cacheLineSize - unsafe.Sizeof(ringSideData{})%cacheLineSize]byte
}

// ringCore is the non-generic state and slot engine shared by Ring[T] and ByteRing.
type ringCore struct {
	region   *Region
	hdr      *ringHeader
	worker   *workerHandle
	dataBase unsafe.Pointer
	dataLen  uint64
	token    uint64 // slot owner token (worker token, or noRecoverToken)

	mode        RingMode
	overwrite   bool
	paddedSlots bool
	fixedSlot   bool
	autoRecover bool
	recoveryCfg RecoveryConfig
	backoffCfg  BackoffConfig

	// Variable-length modes: cap is the data size in bytes. Fixed-slot modes: cap is the slot count.
	cap        uint64
	mask       uint64
	slotStride uint64
	maxMsgSize int

	closed    atomic.Bool
	finalized atomic.Bool

	_    [cacheLineSize]byte
	prod ringSide
	cons ringSide
}

func (c *ringCore) initCore(opt *ringOptions, capVal, slotStride uint64, maxMsg int, fixedSlot bool) {
	c.mode = opt.mode
	c.overwrite = opt.overwrite
	c.paddedSlots = opt.paddedSlots
	c.fixedSlot = fixedSlot
	c.autoRecover = opt.autoRecover
	c.recoveryCfg = opt.recoveryCfg
	c.backoffCfg = opt.backoffCfg
	c.cap = capVal
	c.mask = capVal - 1
	c.slotStride = slotStride
	c.maxMsgSize = maxMsg
	c.prod.rec.init(opt.autoRecover, opt.recoveryCfg)
	c.cons.rec.init(opt.autoRecover, opt.recoveryCfg)
}

// usesRoles reports whether this ring enforces exclusive producer and/or consumer roles.
func (c *ringCore) prodUsesRole() bool { return c.mode == ModeSPSC }
func (c *ringCore) consUsesRole() bool { return c.mode == ModeSPSC || c.mode == ModeMPSC }

// open maps (creating or validating) the ring file and registers this handle's worker.
func (c *ringCore) open(path string, spec ringSpec, opt *ringOptions, coldRepair func(table []workerEntry) uint64) error {
	reg, err := openRegionWithInit(path, int64(spec.totalSize), &opt.regionOptions, func(data []byte, created *bool, lk fileLock) error {
		needInit := *created
		if !needInit {
			hdr, vErr := validateHeaderIntegrity(data, int64(spec.totalSize), spec.magic)
			if vErr == nil {
				vErr = validateHeaderMatch(hdr, spec)
			}
			if vErr != nil {
				if !opt.force {
					return vErr
				}
				// Rebuilding under a live peer would corrupt its view of the ring.
				if err := ensureExclusiveAccess(lk); err != nil {
					return err
				}
				needInit = true
				*created = true
			}
		}

		c.hdr = headerAt(data)
		c.dataBase = unsafe.Add(unsafe.Pointer(&data[0]), int(spec.dataOffset))
		c.dataLen = spec.totalSize - spec.dataOffset

		if needInit {
			clear(data)
			writeHeaderMeta(data, spec)
			c.initSlotsAt(0)
			c.hdr.State.Store(ringStateReady)
		}

		var repair func(table []workerEntry) uint64
		if !needInit && opt.autoRecover {
			repair = coldRepair
		}
		wh, err := registerWorker(c.hdr, data, lk, spec.maxWorkers, opt.autoRecover, repair)
		if err != nil {
			return err
		}
		c.worker = wh
		return nil
	})
	if err != nil {
		return err
	}
	c.region = reg
	if c.autoRecover {
		c.token = c.worker.token
	} else {
		c.token = noRecoverToken
		// Without liveness locks roles cannot be arbitrated; they are trusted to the caller.
		c.prod.role = true
		c.cons.role = true
	}
	return nil
}

// --- Lifecycle: in-flight accounting and deferred finalization ---

func (c *ringCore) enter(s *ringSide) bool {
	s.active.Add(1)
	if c.closed.Load() {
		c.exit(s)
		return false
	}
	return true
}

func (c *ringCore) exit(s *ringSide) {
	if s.active.Add(-1) == 0 && c.closed.Load() {
		_ = c.tryFinalize()
	}
}

func (c *ringCore) enterBoth() bool {
	if !c.enter(&c.prod) {
		return false
	}
	if !c.enter(&c.cons) {
		c.exit(&c.prod)
		return false
	}
	return true
}

func (c *ringCore) exitBoth() {
	c.exit(&c.cons)
	c.exit(&c.prod)
}

// tryFinalize releases roles, unregisters the worker, and unmaps exactly once after Close,
// as soon as no operation is in flight.
func (c *ringCore) tryFinalize() error {
	if c.prod.active.Load() != 0 || c.cons.active.Load() != 0 {
		return nil
	}
	if !c.finalized.CompareAndSwap(false, true) {
		return nil
	}
	if c.autoRecover && c.token != 0 {
		c.hdr.ProducerOwner.CompareAndSwap(c.token, 0)
		c.hdr.ConsumerOwner.CompareAndSwap(c.token, 0)
	}
	c.worker.unregister()
	return c.region.Close()
}

func (c *ringCore) close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.tryFinalize()
}

// --- Roles ---

// ensureProd claims the SPSC producer role on first use.
func (c *ringCore) ensureProd() error {
	if c.prod.role || !c.prodUsesRole() {
		return nil
	}
	return c.claimRole(&c.prod, &c.hdr.ProducerOwner, false)
}

// ensureCons claims the SPSC/MPSC consumer role on first use.
func (c *ringCore) ensureCons() error {
	if c.cons.role || !c.consUsesRole() {
		return nil
	}
	return c.claimRole(&c.cons, &c.hdr.ConsumerOwner, true)
}

//go:noinline
func (c *ringCore) claimRole(s *ringSide, owner *atomic.Uint64, consumer bool) error {
	for {
		cur := owner.Load()
		if cur == c.token {
			s.role = true
			return nil
		}
		if cur != 0 && !c.worker.isOwnerDead(cur) {
			return ErrRoleTaken
		}
		if owner.CompareAndSwap(cur, c.token) {
			if cur != 0 {
				c.hdr.Recovered.Add(1)
			}
			if consumer && c.mode == ModeMPSC {
				c.settleConsumerJournal()
			}
			s.role = true
			return nil
		}
	}
}

// settleConsumerJournal completes an MPSC frame clear interrupted by a consumer crash.
func (c *ringCore) settleConsumerJournal() {
	size := c.hdr.ConsClaimSize.Load()
	if size == 0 {
		return
	}
	pos := c.hdr.ConsClaimPos.Load()
	if c.hdr.Head.Load() == pos && size <= c.cap-(pos&c.mask) {
		c.clearRangeAtomic(pos, pos+size)
		c.hdr.Head.Store(pos + size)
		c.hdr.Recovered.Add(1)
	}
	c.hdr.ConsClaimSize.Store(0)
}

// clearRangeAtomic zeroes [from, to) (8-byte aligned positions) word by word with atomic
// stores, so that it is race-clean against concurrent recovery probes.
func (c *ringCore) clearRangeAtomic(from, to uint64) {
	for p := from; p < to; p += 8 {
		atomic.StoreUint64((*uint64)(unsafe.Add(c.dataBase, int(p&c.mask))), 0)
	}
}

// --- Fixed-slot engine (Ring[T] all modes except SPSC normal, ByteRing MPMC / SPSC+Overwrite) ---
//
// Every slot carries seq (+0) and owner (+8). With autoRecover, every state transition of a slot
// happens while holding its owner word (CAS 0 -> token), and the owner is released only after the
// last transition. A crashed process therefore always leaves its token behind on any slot it was
// modifying, which lets survivors identify and repair exactly that slot (recoverSlot).

func (c *ringCore) slotBase(idx uint64) unsafe.Pointer {
	return unsafe.Add(c.dataBase, int(idx*c.slotStride))
}

// initSlotsAt initializes all fixed slots for an empty ring whose Head == Tail == t.
func (c *ringCore) initSlotsAt(t uint64) {
	if !c.fixedSlot {
		return
	}
	for i := uint64(0); i < c.cap; i++ {
		pos := t + ((i - (t & c.mask)) & c.mask)
		base := c.slotBase(i)
		if c.mode == ModeMPMC {
			atomic.StoreUint64(slotSeqPtr(base), 2*pos)
		} else {
			atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateFree)
		}
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
}

// ownerBusy accounts one failed owner acquisition; false means give up.
func ownerBusy(spins *int) bool {
	*spins++
	if *spins >= ownerSpinLimit {
		return false
	}
	if *spins >= ownerSpinYield {
		runtime.Gosched()
	}
	return true
}

// probe checks (after CheckThreshold stalls at pos) whether the owner of slot idx is dead and
// repairs the slot if so. It returns true when the caller should retry.
func (c *ringCore) probe(s *ringSide, pos, idx uint64) bool {
	if !c.autoRecover {
		return false
	}
	tok := atomic.LoadUint64(slotOwnerPtr(c.slotBase(idx)))
	if tok == 0 || !s.rec.observe(pos) {
		return false
	}
	if !c.worker.isOwnerDead(tok) {
		return false
	}
	return c.recoverSlot(idx, tok)
}

// recoverSlot steals slot idx from the dead owner tok, rolls its interrupted transition
// forward or back, and releases it.
func (c *ringCore) recoverSlot(idx, dead uint64) bool {
	base := c.slotBase(idx)
	sp := slotSeqPtr(base)
	op := slotOwnerPtr(base)
	me := c.token
	if c.worker == nil || c.worker.slot == 0 {
		me = 0 // cold repair before registration: we are alone
	}
	if !atomic.CompareAndSwapUint64(op, dead, me) {
		return false
	}
	seq := atomic.LoadUint64(sp)
	if c.mode == ModeMPMC {
		if seq&1 == 1 {
			// ready(p): a consumer that already advanced Head died before recycling.
			p := seq >> 1
			if int64(c.hdr.Head.Load()-p) > 0 {
				atomic.StoreUint64(sp, 2*(p+c.cap))
			}
		} else if q := seq >> 1; q&c.mask == idx {
			// free(q): a producer that already advanced Tail died before publishing.
			if int64(c.hdr.Tail.Load()-q) > 0 {
				atomic.StoreUint64(sp, 2*q+2)
			}
		} else {
			// skip(p): a consumer that already advanced Head died before recycling.
			p := q - 1
			if int64(c.hdr.Head.Load()-p) > 0 {
				atomic.StoreUint64(sp, 2*(p+c.cap))
			}
		}
	} else {
		p := seq >> 2
		switch seq & 3 {
		case slotStateReady:
			// Producer published the slot but died before advancing Tail.
			c.hdr.Tail.CompareAndSwap(p, p+1)
		case slotStateReading:
			if int64(c.hdr.Head.Load()-p) <= 0 {
				atomic.StoreUint64(sp, p*4+slotStateReady) // message not consumed: redeliver
			} else {
				atomic.StoreUint64(sp, (p+c.cap)*4+slotStateFree)
			}
		case slotStateEvicting:
			if c.hdr.Head.CompareAndSwap(p, p+1) {
				c.hdr.Dropped.Add(1)
			}
			atomic.StoreUint64(sp, (p+c.cap)*4+slotStateFree)
		}
	}
	atomic.StoreUint64(op, 0)
	c.hdr.Recovered.Add(1)
	return true
}

// recoverAll repairs every slot owned by a dead worker and releases dead roles.
func (c *ringCore) recoverAll() uint64 {
	var n uint64
	if c.fixedSlot {
		for i := uint64(0); i < c.cap; i++ {
			tok := atomic.LoadUint64(slotOwnerPtr(c.slotBase(i)))
			if tok != 0 && c.worker.isOwnerDead(tok) && c.recoverSlot(i, tok) {
				n++
			}
		}
	}
	for _, owner := range []*atomic.Uint64{&c.hdr.ProducerOwner, &c.hdr.ConsumerOwner} {
		if tok := owner.Load(); tok != 0 && c.worker.isOwnerDead(tok) {
			owner.CompareAndSwap(tok, 0)
		}
	}
	return n
}

// --- MPMC (2x-stepped Vyukov: seq 2p free, 2p+1 ready, 2p+2 skipped) ---

func (c *ringCore) claimWriteMPMC(s *ringSide) (uint64, unsafe.Pointer, error) {
	if !c.autoRecover {
		for {
			t := c.hdr.Tail.Load()
			base := c.slotBase(t & c.mask)
			diff := int64(atomic.LoadUint64(slotSeqPtr(base)) - 2*t)
			if diff == 0 {
				if c.hdr.Tail.CompareAndSwap(t, t+1) {
					return t, base, nil
				}
			} else if diff < 0 {
				return 0, nil, ErrFull
			}
		}
	}
	spins := 0
	for {
		t := c.hdr.Tail.Load()
		idx := t & c.mask
		base := c.slotBase(idx)
		sp, op := slotSeqPtr(base), slotOwnerPtr(base)
		diff := int64(atomic.LoadUint64(sp) - 2*t)
		if diff > 0 {
			continue // stale Tail
		}
		if diff < 0 {
			if c.probe(s, t, idx) {
				continue
			}
			return 0, nil, ErrFull
		}
		if atomic.CompareAndSwapUint64(op, 0, c.token) {
			if atomic.LoadUint64(sp) == 2*t && c.hdr.Tail.CompareAndSwap(t, t+1) {
				s.rec.reset()
				return t, base, nil
			}
			atomic.StoreUint64(op, 0)
			continue
		}
		if !ownerBusy(&spins) {
			if c.probe(s, t, idx) {
				spins = 0
				continue
			}
			return 0, nil, ErrFull
		}
	}
}

// claimWriteBatchMPMC claims up to want consecutive slots starting at Tail (k == 0: none).
func (c *ringCore) claimWriteBatchMPMC(want uint64) (t, k uint64) {
	for {
		t = c.hdr.Tail.Load()
		k = 0
		for k < want {
			pos := t + k
			base := c.slotBase(pos & c.mask)
			sp, op := slotSeqPtr(base), slotOwnerPtr(base)
			if atomic.LoadUint64(sp) != 2*pos {
				break
			}
			if c.autoRecover {
				if !atomic.CompareAndSwapUint64(op, 0, c.token) {
					break
				}
				if atomic.LoadUint64(sp) != 2*pos {
					atomic.StoreUint64(op, 0)
					break
				}
			}
			k++
		}
		if k == 0 {
			return t, 0
		}
		if c.hdr.Tail.CompareAndSwap(t, t+k) {
			return t, k
		}
		c.releaseOwners(t, k)
	}
}

func (c *ringCore) releaseOwners(from, k uint64) {
	if !c.autoRecover {
		return
	}
	for i := uint64(0); i < k; i++ {
		atomic.StoreUint64(slotOwnerPtr(c.slotBase((from+i)&c.mask)), 0)
	}
}

func (c *ringCore) commitMPMC(pos uint64, base unsafe.Pointer) {
	atomic.StoreUint64(slotSeqPtr(base), 2*pos+1)
	if c.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
}

func (c *ringCore) cancelMPMC(pos uint64, base unsafe.Pointer) {
	atomic.StoreUint64(slotSeqPtr(base), 2*pos+2)
	if c.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
}

func (c *ringCore) releaseMPMC(pos uint64, base unsafe.Pointer) {
	atomic.StoreUint64(slotSeqPtr(base), 2*(pos+c.cap))
	if c.autoRecover {
		atomic.StoreUint64(slotOwnerPtr(base), 0)
	}
}

// byteSlotLen reads a fixed ByteRing slot's stored payload length.
func byteSlotLen(base unsafe.Pointer) int {
	return int(atomic.LoadUint32(byteSlotLenPtr(base)))
}

// lenFits reports whether a ready ByteRing slot fits in a destination of maxLen bytes
// (maxLen < 0 disables the check; corrupted lengths always "fit" so they get consumed).
func (c *ringCore) lenFits(base unsafe.Pointer, maxLen int) bool {
	if maxLen < 0 {
		return true
	}
	n := byteSlotLen(base)
	return n > c.maxMsgSize || n <= maxLen
}

// claimReadMPMC claims the slot at Head. With maxLen >= 0 a message longer than maxLen is
// left in place and ErrBufferTooSmall is returned.
func (c *ringCore) claimReadMPMC(s *ringSide, maxLen int) (uint64, unsafe.Pointer, error) {
	if !c.autoRecover {
		for {
			h := c.hdr.Head.Load()
			base := c.slotBase(h & c.mask)
			sp := slotSeqPtr(base)
			seq := atomic.LoadUint64(sp)
			switch {
			case seq == 2*h+2:
				if c.hdr.Head.CompareAndSwap(h, h+1) {
					atomic.StoreUint64(sp, 2*(h+c.cap))
				}
			case seq == 2*h+1:
				if !c.lenFits(base, maxLen) {
					if atomic.LoadUint64(sp) == seq && c.hdr.Head.Load() == h {
						return 0, nil, ErrBufferTooSmall
					}
					continue
				}
				if c.hdr.Head.CompareAndSwap(h, h+1) {
					return h, base, nil
				}
			case int64(seq-(2*h+1)) < 0:
				return 0, nil, ErrEmpty
			}
		}
	}
	spins := 0
	for {
		h := c.hdr.Head.Load()
		idx := h & c.mask
		base := c.slotBase(idx)
		sp, op := slotSeqPtr(base), slotOwnerPtr(base)
		seq := atomic.LoadUint64(sp)
		if seq == 2*h+1 || seq == 2*h+2 {
			if !atomic.CompareAndSwapUint64(op, 0, c.token) {
				if !ownerBusy(&spins) {
					if c.probe(s, h, idx) {
						spins = 0
						continue
					}
					return 0, nil, ErrEmpty
				}
				continue
			}
			if atomic.LoadUint64(sp) != seq || c.hdr.Head.Load() != h {
				atomic.StoreUint64(op, 0)
				continue
			}
			if seq == 2*h+2 {
				if c.hdr.Head.CompareAndSwap(h, h+1) {
					atomic.StoreUint64(sp, 2*(h+c.cap))
				}
				atomic.StoreUint64(op, 0)
				s.rec.reset()
				continue
			}
			if !c.lenFits(base, maxLen) {
				atomic.StoreUint64(op, 0)
				return 0, nil, ErrBufferTooSmall
			}
			if !c.hdr.Head.CompareAndSwap(h, h+1) {
				atomic.StoreUint64(op, 0)
				continue
			}
			s.rec.reset()
			return h, base, nil
		}
		if int64(seq-(2*h+1)) < 0 {
			if c.probe(s, h, idx) {
				continue
			}
			return 0, nil, ErrEmpty
		}
	}
}

// claimReadBatchMPMC claims up to want consecutive ready slots starting at Head (k == 0: none).
func (c *ringCore) claimReadBatchMPMC(want uint64) (h, k uint64) {
	for {
		h = c.hdr.Head.Load()
		k = 0
		for k < want {
			pos := h + k
			base := c.slotBase(pos & c.mask)
			sp, op := slotSeqPtr(base), slotOwnerPtr(base)
			if atomic.LoadUint64(sp) != 2*pos+1 {
				break
			}
			if c.autoRecover {
				if !atomic.CompareAndSwapUint64(op, 0, c.token) {
					break
				}
				if atomic.LoadUint64(sp) != 2*pos+1 {
					atomic.StoreUint64(op, 0)
					break
				}
			}
			k++
		}
		if k == 0 {
			return h, 0
		}
		if c.hdr.Head.CompareAndSwap(h, h+k) {
			return h, k
		}
		c.releaseOwners(h, k)
	}
}

// --- SPSC + Overwrite (seq = pos*4 + state, owner-serialized eviction) ---

func (c *ringCore) claimWriteOW(s *ringSide) (uint64, unsafe.Pointer, error) {
	spins := 0
	for {
		t := c.hdr.Tail.Load()
		h := c.hdr.Head.Load()
		idx := t & c.mask
		base := c.slotBase(idx)
		sp, op := slotSeqPtr(base), slotOwnerPtr(base)
		if !atomic.CompareAndSwapUint64(op, 0, c.token) {
			if !ownerBusy(&spins) {
				if c.probe(s, t, idx) {
					spins = 0
					continue
				}
				return 0, nil, ErrSlotPinned
			}
			continue
		}
		if c.hdr.Tail.Load() != t {
			atomic.StoreUint64(op, 0)
			continue
		}
		if int64(t-h) < int64(c.cap) {
			if atomic.LoadUint64(sp) == t*4+slotStateFree {
				s.rec.reset()
				return t, base, nil
			}
			// The consumer is still recycling this slot (transient).
			atomic.StoreUint64(op, 0)
			if !ownerBusy(&spins) {
				return 0, nil, ErrSlotPinned
			}
			continue
		}
		// Full: evict the oldest element (slot of Head) while holding its owner.
		if !atomic.CompareAndSwapUint64(sp, h*4+slotStateReady, h*4+slotStateEvicting) {
			atomic.StoreUint64(op, 0)
			if !ownerBusy(&spins) {
				return 0, nil, ErrSlotPinned
			}
			continue
		}
		if !c.hdr.Head.CompareAndSwap(h, h+1) {
			atomic.StoreUint64(sp, h*4+slotStateReady)
			atomic.StoreUint64(op, 0)
			continue
		}
		c.hdr.Dropped.Add(1)
		s.rec.reset()
		return t, base, nil
	}
}

func (c *ringCore) commitOW(pos uint64, base unsafe.Pointer) {
	atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateReady)
	c.hdr.Tail.Store(pos + 1)
	atomic.StoreUint64(slotOwnerPtr(base), 0)
}

func (c *ringCore) cancelOW(pos uint64, base unsafe.Pointer) {
	atomic.StoreUint64(slotSeqPtr(base), pos*4+slotStateFree)
	atomic.StoreUint64(slotOwnerPtr(base), 0)
}

// claimReadOW claims the slot at Head (state Reading, owner held).
func (c *ringCore) claimReadOW(s *ringSide, maxLen int) (uint64, unsafe.Pointer, error) {
	spins := 0
	for {
		h := c.hdr.Head.Load()
		t := c.hdr.Tail.Load()
		if int64(t-h) <= 0 {
			s.rec.reset()
			return 0, nil, ErrEmpty
		}
		idx := h & c.mask
		base := c.slotBase(idx)
		sp, op := slotSeqPtr(base), slotOwnerPtr(base)
		if !atomic.CompareAndSwapUint64(op, 0, c.token) {
			if !ownerBusy(&spins) {
				if c.probe(s, h, idx) {
					spins = 0
					continue
				}
				return 0, nil, ErrEmpty
			}
			continue
		}
		if c.hdr.Head.Load() != h || atomic.LoadUint64(sp) != h*4+slotStateReady {
			atomic.StoreUint64(op, 0)
			if !ownerBusy(&spins) {
				return 0, nil, ErrEmpty
			}
			continue
		}
		if !c.lenFits(base, maxLen) {
			atomic.StoreUint64(op, 0)
			return 0, nil, ErrBufferTooSmall
		}
		atomic.StoreUint64(sp, h*4+slotStateReading)
		s.rec.reset()
		return h, base, nil
	}
}

func (c *ringCore) releaseOW(pos uint64, base unsafe.Pointer) {
	c.hdr.Head.CompareAndSwap(pos, pos+1)
	atomic.StoreUint64(slotSeqPtr(base), (pos+c.cap)*4+slotStateFree)
	atomic.StoreUint64(slotOwnerPtr(base), 0)
}

// --- Cold repair (no live peer exists) ---

func (c *ringCore) coldRepairFixed() uint64 {
	var repaired uint64
	h := c.hdr.Head.Load()
	t := c.hdr.Tail.Load()
	if int64(t-h) < 0 || t-h > c.cap {
		pos := max(h, t)
		c.hdr.Head.Store(pos)
		c.hdr.Tail.Store(pos)
		c.initSlotsAt(pos)
		return c.cap
	}
	// recoverSlot bumps Recovered itself, so stolen slots are not part of the returned count.
	for i := uint64(0); i < c.cap; i++ {
		if tok := atomic.LoadUint64(slotOwnerPtr(c.slotBase(i))); tok != 0 {
			c.recoverSlot(i, tok)
		}
	}
	h = c.hdr.Head.Load()
	t = c.hdr.Tail.Load()

	if c.mode == ModeMPMC {
		for pos := h; pos != h+c.cap; pos++ {
			sp := slotSeqPtr(c.slotBase(pos & c.mask))
			seq := atomic.LoadUint64(sp)
			if int64(pos-t) < 0 {
				if seq != 2*pos+1 && seq != 2*pos+2 {
					atomic.StoreUint64(sp, 2*pos+2)
					repaired++
				}
			} else if seq != 2*pos {
				atomic.StoreUint64(sp, 2*pos)
				repaired++
			}
		}
		return repaired
	}

	// Overwrite: skip leading invalid slots, truncate at the first interior invalid slot.
	for h != t && atomic.LoadUint64(slotSeqPtr(c.slotBase(h&c.mask))) != h*4+slotStateReady {
		atomic.StoreUint64(slotSeqPtr(c.slotBase(h&c.mask)), (h+c.cap)*4+slotStateFree)
		h++
		repaired++
	}
	for pos := h; pos != t; pos++ {
		if atomic.LoadUint64(slotSeqPtr(c.slotBase(pos&c.mask))) != pos*4+slotStateReady {
			repaired += t - pos
			t = pos
			break
		}
	}
	c.hdr.Head.Store(h)
	c.hdr.Tail.Store(t)
	for pos := t; pos != h+c.cap; pos++ {
		sp := slotSeqPtr(c.slotBase(pos & c.mask))
		if atomic.LoadUint64(sp) != pos*4+slotStateFree {
			atomic.StoreUint64(sp, pos*4+slotStateFree)
		}
	}
	return repaired
}

// --- Shared public-API helpers ---

// resetDrain discards all queued data while keeping cursors monotonic (Head = Tail), so that
// cursor caches held by other attached handles stay valid.
func (c *ringCore) resetDrain() error {
	if !c.enterBoth() {
		return ErrClosed
	}
	defer c.exitBoth()
	if c.prod.busy {
		return ErrAlreadyReserved
	}
	if c.cons.busy {
		return ErrAlreadyPinned
	}
	t := c.hdr.Tail.Load()
	c.hdr.Head.Store(t)
	c.hdr.Dropped.Store(0)
	c.hdr.Recovered.Store(0)
	c.hdr.ConsClaimSize.Store(0)
	clear(unsafe.Slice((*byte)(c.dataBase), int(c.dataLen)))
	c.initSlotsAt(t)
	c.prod.cached = t
	c.cons.cached = t
	c.prod.rec.reset()
	c.cons.rec.reset()
	return nil
}

func (c *ringCore) stats() RingStats {
	st := RingStats{Cap: c.cap, Mode: c.mode, Overwrite: c.overwrite, MaxMessageSize: c.maxMsgSize}
	if !c.enter(&c.cons) {
		return st
	}
	defer c.exit(&c.cons)
	h := c.hdr.Head.Load()
	t := c.hdr.Tail.Load()
	if d := int64(t - h); d > 0 {
		st.Len = min(uint64(d), c.cap)
	}
	st.Head = h
	st.Tail = t
	st.Dropped = c.hdr.Dropped.Load()
	st.Recovered = c.hdr.Recovered.Load()
	return st
}

func (c *ringCore) activeWorkers() (int, error) {
	if !c.enter(&c.cons) {
		return 0, ErrClosed
	}
	defer c.exit(&c.cons)
	return c.worker.activeWorkers(), nil
}

func (c *ringCore) flush() error {
	if !c.enter(&c.cons) {
		return ErrClosed
	}
	defer c.exit(&c.cons)
	return c.region.Flush()
}

func (c *ringCore) recoverNow(extra func() uint64) (int, error) {
	if !c.enter(&c.cons) {
		return 0, ErrClosed
	}
	defer c.exit(&c.cons)
	if !c.autoRecover || c.worker == nil {
		return 0, nil
	}
	n := c.recoverAll()
	if extra != nil {
		n += extra()
	}
	c.worker.clearDeadWorkerTokens()
	return int(n), nil
}

func errCorruptedLen(n, max int) error {
	return fmt.Errorf("%w: stored message length %d exceeds max %d", ErrCorrupted, n, max)
}

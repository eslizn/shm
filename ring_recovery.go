package shm

import (
	"fmt"
	"os"
	"sync/atomic"
	"unsafe"
)

const (
	slotStateFree     uint64 = 0
	slotStateReady    uint64 = 1
	slotStateReading  uint64 = 2
	slotStateEvicting uint64 = 3
)

// recoveryTracker counts consecutive stalls at the same position so that kernel liveness
// probes (system calls) are only issued after CheckThreshold stalls.
type recoveryTracker struct {
	thresh    int64
	stuckPos  atomic.Uint64
	stuckHits atomic.Int64
}

func (rt *recoveryTracker) init(enabled bool, cfg RecoveryConfig) {
	rt.thresh = 0
	if enabled {
		rt.thresh = int64(cfg.CheckThreshold)
		if rt.thresh <= 0 {
			rt.thresh = defaultCheckThreshold
		}
	}
}

func (rt *recoveryTracker) reset() {
	if rt.stuckHits.Load() != 0 {
		rt.stuckHits.Store(0)
	}
}

// observe records a stall at pos and reports whether a liveness probe is due.
func (rt *recoveryTracker) observe(pos uint64) bool {
	if rt.thresh == 0 {
		return false
	}
	if rt.stuckHits.Load() == 0 || rt.stuckPos.Load() != pos {
		rt.stuckPos.Store(pos)
		rt.stuckHits.Store(1)
		return rt.thresh <= 1
	}
	hits := rt.stuckHits.Add(1)
	return hits >= rt.thresh && hits%rt.thresh == 0
}

type workerHandle struct {
	hdr        *ringHeader
	table      []workerEntry
	lock       fileLock
	maxWorkers int
	slot       int
	token      uint64
	enabled    bool
}

// claimPending reports whether a worker entry journals an MPSC reservation that the
// consumer has not passed yet (and that may therefore still be needed for recovery).
func claimPending(e *workerEntry, head uint64) bool {
	return e.ClaimSize.Load() != 0 && int64(e.ClaimPos.Load()-head) >= 0
}

// registerWorker detects cold restarts via the global lock (invoking coldRepairFn while
// the stale worker table, including its journals, is still intact), then acquires an exclusive
// worker liveness lock and records a unique owner token.
func registerWorker(hdr *ringHeader, data []byte, lock fileLock, maxWorkers int, autoRecover bool, coldRepairFn func(table []workerEntry) uint64) (*workerHandle, error) {
	table := workerTableAt(data, maxWorkers)
	wh := &workerHandle{
		hdr:        hdr,
		table:      table,
		lock:       lock,
		maxWorkers: maxWorkers,
		enabled:    autoRecover && lock != nil,
	}
	if !wh.enabled {
		return wh, nil
	}

	alone, err := lock.tryLockGlobalExclusive()
	if err != nil {
		return nil, err
	}
	if alone {
		// No live peers: repair using the journals, then drop every stale entry and role.
		if coldRepairFn != nil {
			if repaired := coldRepairFn(table); repaired > 0 {
				hdr.Recovered.Add(repaired)
			}
		}
		for i := range table {
			table[i].Token.Store(0)
			table[i].PID.Store(0)
			table[i].ClaimSize.Store(0)
			table[i].ClaimPos.Store(0)
		}
		hdr.ProducerOwner.Store(0)
		hdr.ConsumerOwner.Store(0)
		hdr.ConsClaimSize.Store(0)
	}
	if err := lock.lockGlobalShared(); err != nil {
		return nil, err
	}

	slot := 0
	head := hdr.Head.Load()
	// Pass 0 prefers entries without a pending journal so that dead producers' journals
	// survive until the consumer has used them; pass 1 takes any free liveness slot.
	for pass := 0; pass < 2 && slot == 0; pass++ {
		for s := 1; s <= maxWorkers; s++ {
			if pass == 0 && claimPending(&table[s-1], head) {
				continue
			}
			ok, err := lock.tryLockWorker(s)
			if err != nil {
				_ = lock.unlockGlobal()
				return nil, err
			}
			if ok {
				slot = s
				break
			}
		}
	}
	if slot == 0 {
		_ = lock.unlockGlobal()
		return nil, fmt.Errorf("%w: all %d worker slots are occupied", ErrTooManyWorkers, maxWorkers)
	}

	epoch := hdr.NextWorkerEpoch.Add(1)
	if epoch == 0 {
		epoch = hdr.NextWorkerEpoch.Add(1)
	}
	tok := makeOwnerToken(epoch, slot)
	e := &table[slot-1]
	e.PID.Store(int64(os.Getpid()))
	e.ClaimSize.Store(0)
	e.ClaimPos.Store(0)
	e.Token.Store(tok)
	wh.slot = slot
	wh.token = tok
	return wh, nil
}

func (w *workerHandle) unregister() {
	if w == nil || !w.enabled {
		return
	}
	if w.slot > 0 && w.slot <= len(w.table) {
		e := &w.table[w.slot-1]
		e.ClaimSize.Store(0)
		e.Token.CompareAndSwap(w.token, 0)
		e.PID.Store(0)
		_ = w.lock.unlockWorker(w.slot)
		w.slot = 0
		w.token = 0
	}
	_ = w.lock.unlockGlobal()
}

// entry returns this handle's own worker table entry (nil when recovery is disabled).
func (w *workerHandle) entry() *workerEntry {
	if w == nil || !w.enabled || w.slot <= 0 {
		return nil
	}
	return &w.table[w.slot-1]
}

// isSlotAlive reports whether the worker registered in table slot s (1-based) is alive.
func (w *workerHandle) isSlotAlive(s int) bool {
	if s == w.slot {
		return true
	}
	alive, err := w.lock.isWorkerAlive(s)
	return err != nil || alive // be conservative on probe errors
}

// isOwnerDead reports whether tok belongs to a handle that is gone: its worker entry no longer
// carries tok (closed / re-registered) or its kernel liveness lock is free (process died).
func (w *workerHandle) isOwnerDead(tok uint64) bool {
	if w == nil || !w.enabled || tok == 0 {
		return false
	}
	slot := ownerTokenSlot(tok)
	if slot <= 0 || slot > w.maxWorkers {
		return true
	}
	if tok == w.token {
		return false
	}
	if w.table[slot-1].Token.Load() != tok {
		return true
	}
	return !w.isSlotAlive(slot)
}

func (w *workerHandle) activeWorkers() int {
	if w == nil || !w.enabled {
		return 0
	}
	count := 0
	for s := 1; s <= w.maxWorkers; s++ {
		if s == w.slot {
			count++
			continue
		}
		if w.table[s-1].Token.Load() == 0 {
			continue
		}
		if alive, err := w.lock.isWorkerAlive(s); err == nil && alive {
			count++
		}
	}
	return count
}

// clearDeadWorkerTokens cleans stale WorkerTable entries whose kernel locks are free,
// keeping entries whose MPSC journal may still be needed by the consumer.
func (w *workerHandle) clearDeadWorkerTokens() {
	if w == nil || !w.enabled {
		return
	}
	head := w.hdr.Head.Load()
	for s := 1; s <= w.maxWorkers; s++ {
		if s == w.slot {
			continue
		}
		e := &w.table[s-1]
		tok := e.Token.Load()
		if tok == 0 || claimPending(e, head) {
			continue
		}
		if alive, err := w.lock.isWorkerAlive(s); err == nil && !alive {
			if e.Token.CompareAndSwap(tok, 0) {
				e.ClaimSize.Store(0)
				e.PID.Store(0)
			}
		}
	}
}

// --- Shared fixed-slot metadata pointers (used by Ring[T] and fixed-slot ByteRing) ---

func slotSeqPtr(base unsafe.Pointer) *uint64 {
	return (*uint64)(base)
}

func slotOwnerPtr(base unsafe.Pointer) *uint64 {
	return (*uint64)(unsafe.Add(base, 8))
}

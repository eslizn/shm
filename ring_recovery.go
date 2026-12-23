package shm

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	slotStateFree     uint64 = 0
	slotStateReady    uint64 = 1
	slotStateReading  uint64 = 2
	slotStateEvicting uint64 = 3
)

type recoveryTracker struct {
	cfg         RecoveryConfig
	enabled     bool
	stuckPos    atomic.Uint64
	stuckHits   atomic.Int64
	stuckAtNano atomic.Int64
}

func newRecoveryTracker(enabled bool, cfg RecoveryConfig) recoveryTracker {
	return recoveryTracker{
		cfg:     cfg,
		enabled: enabled,
	}
}

func (rt *recoveryTracker) reset() {
	if rt.stuckHits.Load() != 0 {
		rt.stuckHits.Store(0)
		rt.stuckAtNano.Store(0)
	}
}

// observe records a stall at pos and returns (shouldProbe, timedOut).
func (rt *recoveryTracker) observe(pos uint64) (bool, bool) {
	if !rt.enabled {
		return false, false
	}
	hits := rt.stuckHits.Load()
	if hits == 0 || rt.stuckPos.Load() != pos {
		rt.stuckPos.Store(pos)
		rt.stuckHits.Store(1)
		rt.stuckAtNano.Store(time.Now().UnixNano())
		return false, false
	}
	hits = rt.stuckHits.Add(1)
	thresh := int64(rt.cfg.CheckThreshold)
	if hits < thresh || hits%thresh != 0 {
		return false, false
	}
	since := rt.stuckAtNano.Load()
	if since == 0 {
		rt.stuckAtNano.Store(time.Now().UnixNano())
		return true, false
	}
	timedOut := time.Since(time.Unix(0, since)) >= rt.cfg.StallTimeout
	return true, timedOut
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

// registerWorker detects cold restarts via the Byte 1 global lock, optionally invoking coldRepairFn,
// then acquires an exclusive Byte 1+slot worker liveness lock and records its unique token.
func registerWorker(hdr *ringHeader, data []byte, lock fileLock, maxWorkers int, autoRecover bool, coldRepairFn func() uint64) (*workerHandle, error) {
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
		// 0 live peers exist: safely clear stale worker table and run cold-restart repair.
		for i := range table {
			table[i].Token.Store(0)
			table[i].PID = 0
		}
		if coldRepairFn != nil {
			if repaired := coldRepairFn(); repaired > 0 {
				hdr.Recovered.Add(repaired)
			}
		}
	}
	if err := lock.lockGlobalShared(); err != nil {
		return nil, err
	}

	slot := 0
	for s := 1; s <= maxWorkers; s++ {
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
	if slot == 0 {
		_ = lock.unlockGlobal()
		return nil, fmt.Errorf("%w: all %d worker slots are occupied", ErrTooManyWorkers, maxWorkers)
	}

	epoch := hdr.NextWorkerEpoch.Add(1)
	if epoch == 0 {
		epoch = hdr.NextWorkerEpoch.Add(1)
	}
	tok := makeOwnerToken(epoch, slot)
	table[slot-1].PID = int64(os.Getpid())
	table[slot-1].Token.Store(tok)
	wh.slot = slot
	wh.token = tok
	return wh, nil
}

func (w *workerHandle) unregister() {
	if w == nil || !w.enabled {
		return
	}
	if w.slot > 0 && w.slot <= len(w.table) {
		w.table[w.slot-1].Token.CompareAndSwap(w.token, 0)
		w.table[w.slot-1].PID = 0
		_ = w.lock.unlockWorker(w.slot)
		w.slot = 0
		w.token = 0
	}
	_ = w.lock.unlockGlobal()
}

func (w *workerHandle) isOwnerDead(tok uint64) bool {
	if w == nil || !w.enabled || tok == 0 {
		return false
	}
	slot := ownerTokenSlot(tok)
	if slot <= 0 || slot > w.maxWorkers {
		return true
	}
	if slot == w.slot && tok == w.token {
		return false
	}
	// Fast path: slot already unregistered or reused by a newer epoch (0 syscalls).
	if w.table[slot-1].Token.Load() != tok {
		return true
	}
	alive, err := w.lock.isWorkerAlive(slot)
	if err != nil {
		return false
	}
	return !alive
}

func (w *workerHandle) hasAnyDeadWorker() bool {
	if w == nil || !w.enabled {
		return false
	}
	for s := 1; s <= w.maxWorkers; s++ {
		if s == w.slot {
			continue
		}
		tok := w.table[s-1].Token.Load()
		if tok == 0 {
			continue
		}
		alive, err := w.lock.isWorkerAlive(s)
		if err == nil && !alive {
			return true
		}
	}
	return false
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
		alive, err := w.lock.isWorkerAlive(s)
		if err == nil && alive {
			count++
		}
	}
	return count
}

// clearDeadWorkerTokens cleans stale WorkerTable entries whose kernel locks are free.
func (w *workerHandle) clearDeadWorkerTokens() {
	if w == nil || !w.enabled {
		return
	}
	for s := 1; s <= w.maxWorkers; s++ {
		if s == w.slot {
			continue
		}
		tok := w.table[s-1].Token.Load()
		if tok == 0 {
			continue
		}
		alive, err := w.lock.isWorkerAlive(s)
		if err == nil && !alive {
			w.table[s-1].Token.CompareAndSwap(tok, 0)
			w.table[s-1].PID = 0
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

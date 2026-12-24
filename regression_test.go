package shm

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Regression tests for the issues found in the full project review.

// fakeDeadToken returns an owner token for worker slot s whose WorkerTable entry does not carry
// it, so isOwnerDead reports it as dead (simulating a crashed process).
func fakeDeadToken(slot int) uint64 { return makeOwnerToken(987654, slot) }

func TestRegressionNameValidation(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "a")
	finder := dirFinder(sub)
	for _, name := range []string{"../escaped", "x/../../escaped", "/abs/name", "..", ".", "dir/", "nul\x00"} {
		_, err := OpenRegion(64, WithName(name), WithFinder(finder))
		require.ErrorIs(t, err, ErrInvalidOption, "name %q", name)
	}
}

func TestRegressionNilAndClosedHandles(t *testing.T) {
	var nr *Ring[int64]
	require.Equal(t, RingStats{}, nr.Stats())
	_, err := nr.ActiveWorkers()
	require.ErrorIs(t, err, ErrClosed)
	var nb *ByteRing
	require.Equal(t, RingStats{}, nb.Stats())
	_, err = nb.ActiveWorkers()
	require.ErrorIs(t, err, ErrClosed)

	r, err := NewRing[int64](8, WithName("closed-stats"), WithFinder(tempFinder(t)))
	require.NoError(t, err)
	require.NoError(t, r.TryPush(1))
	require.NoError(t, r.Close())
	st := r.Stats() // must not touch the unmapped header
	require.Equal(t, uint64(8), st.Cap)
	require.Equal(t, uint64(0), st.Len)
	_, err = r.ActiveWorkers()
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, r.TryPush(1), ErrClosed)
	require.ErrorIs(t, r.Reset(), ErrClosed)
	_, err = r.Recover()
	require.ErrorIs(t, err, ErrClosed)
}

func TestRegressionActiveWorkers(t *testing.T) {
	finder := tempFinder(t)
	r1, err := NewRing[int64](8, WithName("aw"), WithFinder(finder), WithMode(ModeMPMC))
	require.NoError(t, err)
	defer r1.Close()
	r2, err := AttachRing[int64](WithName("aw"), WithFinder(finder))
	require.NoError(t, err)
	n, err := r1.ActiveWorkers()
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoError(t, r2.Close())
	n, err = r1.ActiveWorkers()
	require.NoError(t, err)
	require.Equal(t, 1, n)

	nr, err := NewByteRing(1024, WithName("aw-norec"), WithFinder(finder), WithMode(ModeMPSC), WithAutoRecover(false))
	require.NoError(t, err)
	defer nr.Close()
	n, err = nr.ActiveWorkers()
	require.NoError(t, err)
	require.Equal(t, 0, n)
}

func TestRegressionResetWithPeerHandles(t *testing.T) {
	t.Run("RingSPSC", func(t *testing.T) {
		finder := tempFinder(t)
		p, err := NewRing[int64](8, WithName("rs"), WithFinder(finder))
		require.NoError(t, err)
		defer p.Close()
		c, err := AttachRing[int64](WithName("rs"), WithFinder(finder))
		require.NoError(t, err)
		defer c.Close()
		for i := int64(1); i <= 5; i++ {
			require.NoError(t, p.TryPush(i))
		}
		for i := 0; i < 5; i++ {
			_, err := c.TryPop()
			require.NoError(t, err)
		}
		require.NoError(t, p.TryPush(6))
		require.NoError(t, p.Reset())
		// The consumer's cached Tail must not resurrect discarded/stale elements.
		for i := 0; i < 3; i++ {
			_, err := c.TryPop()
			require.ErrorIs(t, err, ErrEmpty)
		}
		require.Equal(t, uint64(0), c.Stats().Len)
		for i := int64(10); i < 18; i++ {
			require.NoError(t, p.TryPush(i))
		}
		require.ErrorIs(t, p.TryPush(99), ErrFull)
		for i := int64(10); i < 18; i++ {
			v, err := c.TryPop()
			require.NoError(t, err)
			require.Equal(t, i, v)
		}
	})

	modes := []struct {
		name string
		size uint64
		opts []RingOption
	}{
		{"SPSC", 256, []RingOption{WithMode(ModeSPSC)}},
		{"SPSCOverwrite", 1024, []RingOption{WithMode(ModeSPSC), WithOverwrite(true), WithMaxMessageSize(64)}},
		{"MPSC", 256, []RingOption{WithMode(ModeMPSC)}},
		{"MPMC", 1024, []RingOption{WithMode(ModeMPMC), WithMaxMessageSize(64)}},
	}
	for _, tc := range modes {
		t.Run("ByteRing"+tc.name, func(t *testing.T) {
			finder := tempFinder(t)
			p, err := NewByteRing(tc.size, append([]RingOption{WithName("brs"), WithFinder(finder)}, tc.opts...)...)
			require.NoError(t, err)
			defer p.Close()
			c, err := AttachByteRing(WithName("brs"), WithFinder(finder))
			require.NoError(t, err)
			defer c.Close()
			dst := make([]byte, 64)
			for i := 0; i < 3; i++ {
				require.NoError(t, p.TryPush([]byte("old")))
			}
			_, err = c.TryPop(dst)
			require.NoError(t, err)
			require.NoError(t, p.Reset())
			_, err = c.TryPop(dst)
			require.ErrorIs(t, err, ErrEmpty)
			for i := 0; i < 20; i++ {
				require.NoError(t, p.TryPush([]byte{byte(i)}))
				got, err := c.TryPop(dst)
				require.NoError(t, err)
				require.Equal(t, []byte{byte(i)}, got)
			}
		})
	}

	t.Run("RefusedWhileBusy", func(t *testing.T) {
		r, err := NewRing[int64](8, WithName("rb"), WithFinder(tempFinder(t)))
		require.NoError(t, err)
		defer r.Close()
		ws, err := r.TryReserve()
		require.NoError(t, err)
		require.ErrorIs(t, r.Reset(), ErrAlreadyReserved)
		ws.Cancel()
		require.NoError(t, r.TryPush(1))
		rs, err := r.TryPeek()
		require.NoError(t, err)
		require.ErrorIs(t, r.Reset(), ErrAlreadyPinned)
		rs.Release()
		require.NoError(t, r.Reset())
	})
}

func TestRegressionForceWhileAttached(t *testing.T) {
	t.Run("Region", func(t *testing.T) {
		finder := tempFinder(t)
		a, err := OpenRegion(64, WithName("fr"), WithFinder(finder))
		require.NoError(t, err)
		_, err = OpenRegion(128, WithName("fr"), WithFinder(finder), WithForce(true))
		require.ErrorIs(t, err, ErrBusy)
		require.NoError(t, a.Close())
		b, err := OpenRegion(128, WithName("fr"), WithFinder(finder), WithForce(true))
		require.NoError(t, err)
		require.True(t, b.Created())
		require.NoError(t, b.Close())
	})
	t.Run("Ring", func(t *testing.T) {
		finder := tempFinder(t)
		a, err := NewRing[int64](8, WithName("fw"), WithFinder(finder))
		require.NoError(t, err)
		require.NoError(t, a.TryPush(42))
		_, err = NewRing[int64](16, WithName("fw"), WithFinder(finder), WithForce(true))
		require.ErrorIs(t, err, ErrBusy)
		_, err = NewRing[uint32](8, WithName("fw"), WithFinder(finder), WithForce(true))
		require.ErrorIs(t, err, ErrBusy)
		// The live peer is untouched.
		v, err := a.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(42), v)
		require.NoError(t, a.Close())
		b, err := NewRing[int64](16, WithName("fw"), WithFinder(finder), WithForce(true))
		require.NoError(t, err)
		require.True(t, b.Created())
		require.NoError(t, b.Close())
	})
	t.Run("ByteRing", func(t *testing.T) {
		finder := tempFinder(t)
		a, err := NewByteRing(256, WithName("fb"), WithFinder(finder), WithMode(ModeMPSC))
		require.NoError(t, err)
		_, err = NewByteRing(256, WithName("fb"), WithFinder(finder), WithMode(ModeSPSC), WithForce(true))
		require.ErrorIs(t, err, ErrBusy)
		require.NoError(t, a.Close())
		b, err := NewByteRing(256, WithName("fb"), WithFinder(finder), WithMode(ModeSPSC), WithForce(true))
		require.NoError(t, err)
		require.True(t, b.Created())
		require.NoError(t, b.Close())
	})
}

type regObjA struct{ X int64 }
type regObjB struct{ Y float64 }
type regObjC struct{ X, Y int64 }

func TestRegressionObjectHeader(t *testing.T) {
	finder := tempFinder(t)
	a, err := New[regObjA](WithName("obj"), WithFinder(finder))
	require.NoError(t, err)
	require.Equal(t, 8, a.Size())
	require.Equal(t, objectHeaderSize+8, a.Region().Size())
	a.Data().X = 7

	// Same size, different type: layout mismatch instead of silently aliasing memory.
	_, err = New[regObjB](WithName("obj"), WithFinder(finder))
	require.ErrorIs(t, err, ErrLayoutMismatch)
	// Rebuilding under a live handle is refused (same size and different size).
	_, err = New[regObjB](WithName("obj"), WithFinder(finder), WithForce(true))
	require.ErrorIs(t, err, ErrBusy)
	_, err = New[regObjC](WithName("obj"), WithFinder(finder), WithForce(true))
	require.ErrorIs(t, err, ErrBusy)

	// Reopening with the right type preserves data; Reset keeps the header.
	a2, err := New[regObjA](WithName("obj"), WithFinder(finder))
	require.NoError(t, err)
	require.Equal(t, int64(7), a2.Data().X)
	require.NoError(t, a2.Reset())
	require.Equal(t, int64(0), a.Data().X)
	require.NoError(t, a2.Close())
	require.NoError(t, a.Close())

	b, err := New[regObjB](WithName("obj"), WithFinder(finder), WithForce(true))
	require.NoError(t, err)
	require.True(t, b.Created())
	require.NoError(t, b.Close())

	// Corrupted header.
	reg, err := OpenRegion(int64(objectHeaderSize+8), WithName("obj"), WithFinder(finder))
	require.NoError(t, err)
	reg.Bytes()[0] ^= 0xFF
	require.NoError(t, reg.Close())
	_, err = New[regObjB](WithName("obj"), WithFinder(finder))
	require.ErrorIs(t, err, ErrCorrupted)
	fixed, err := New[regObjB](WithName("obj"), WithFinder(finder), WithForce(true))
	require.NoError(t, err)
	require.NoError(t, fixed.Close())
}

func TestRegressionShmDirEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envShmDir, dir)
	r, err := OpenRegion(64, WithName("envdir"))
	require.NoError(t, err)
	defer r.Unlink()
	defer r.Close()
	require.Equal(t, filepath.Join(dir, "envdir"), r.Path())
}

func TestRegressionBackoffConfig(t *testing.T) {
	require.Equal(t, defaultBackoffConfig(), normalizeBackoffConfig(BackoffConfig{}))
	cfg := normalizeBackoffConfig(BackoffConfig{SpinCount: -3, YieldCount: -1, MinSleep: time.Millisecond, MaxSleep: time.Microsecond})
	require.Equal(t, -1, cfg.SpinCount)
	require.Equal(t, -1, cfg.YieldCount)
	require.Equal(t, time.Millisecond, cfg.MaxSleep)
	require.Equal(t, cfg, normalizeBackoffConfig(cfg)) // idempotent
	bo := newBackoff(BackoffConfig{SpinCount: -1, YieldCount: -1})
	require.Equal(t, 0, bo.spins)
	require.Equal(t, 0, bo.yields)
	bo.close()

	r, err := NewRing[int64](8, WithName("bo"), WithFinder(tempFinder(t)), WithBackoff(BackoffConfig{SpinCount: -1, YieldCount: -1}))
	require.NoError(t, err)
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err = r.Pop(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRegressionFixedSlotAttachDifferentBuffer(t *testing.T) {
	finder := tempFinder(t)
	a, err := NewByteRing(16384, WithName("fs"), WithFinder(finder), WithMode(ModeMPMC), WithMaxMessageSize(2048))
	require.NoError(t, err)
	defer a.Close()
	// floor_pow2(20000/2048) == 8 slots, same layout as 16384/2048.
	b, err := NewByteRing(20000, WithName("fs"), WithFinder(finder), WithMode(ModeMPMC), WithMaxMessageSize(2048))
	require.NoError(t, err)
	defer b.Close()
	require.Equal(t, a.Stats().Cap, b.Stats().Cap)
	require.NoError(t, b.TryPush([]byte("x")))
	got, err := a.TryPopAlloc()
	require.NoError(t, err)
	require.Equal(t, "x", string(got))
}

func TestRegressionSPSCRoles(t *testing.T) {
	finder := tempFinder(t)
	p1, err := NewRing[int64](8, WithName("roles"), WithFinder(finder))
	require.NoError(t, err)
	require.NoError(t, p1.TryPush(1))
	p2, err := AttachRing[int64](WithName("roles"), WithFinder(finder))
	require.NoError(t, err)
	defer p2.Close()
	require.ErrorIs(t, p2.TryPush(2), ErrRoleTaken)
	require.NoError(t, p1.Close()) // releases the producer role
	require.NoError(t, p2.TryPush(2))

	// A dead role owner is taken over (and counted as a recovery).
	c, err := AttachRing[int64](WithName("roles"), WithFinder(finder))
	require.NoError(t, err)
	defer c.Close()
	c.hdr.ConsumerOwner.Store(fakeDeadToken(100))
	before := c.Stats().Recovered
	v, err := c.TryPop()
	require.NoError(t, err)
	require.Equal(t, int64(1), v)
	require.Greater(t, c.Stats().Recovered, before)

	// Without autoRecover roles are not arbitrated.
	n1, err := NewRing[int64](8, WithName("roles-nr"), WithFinder(finder), WithAutoRecover(false))
	require.NoError(t, err)
	defer n1.Close()
	n2, err := AttachRing[int64](WithName("roles-nr"), WithFinder(finder))
	require.NoError(t, err)
	defer n2.Close()
	require.NoError(t, n1.TryPush(1))
	v, err = n2.TryPop()
	require.NoError(t, err)
	require.Equal(t, int64(1), v)
}

func TestRegressionCloseConcurrentWithOps(t *testing.T) {
	finder := tempFinder(t)
	allowed := func(err error) bool {
		return err == nil || errors.Is(err, ErrFull) || errors.Is(err, ErrEmpty) || errors.Is(err, ErrClosed) || errors.Is(err, ErrSlotPinned)
	}
	t.Run("RingMPMC", func(t *testing.T) {
		r, err := NewRing[int64](64, WithName("cc"), WithFinder(finder), WithMode(ModeMPMC))
		require.NoError(t, err)
		var wg sync.WaitGroup
		var bad atomic.Value
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dst := make([]int64, 4)
				for {
					e1 := r.TryPush(1)
					_, e2 := r.TryPop()
					_, e3 := r.TryPopBatch(dst)
					_ = r.Stats()
					for _, e := range []error{e1, e2, e3} {
						if !allowed(e) {
							bad.Store(e)
						}
					}
					if errors.Is(e1, ErrClosed) {
						return
					}
				}
			}()
		}
		time.Sleep(5 * time.Millisecond)
		require.NoError(t, r.Close())
		wg.Wait()
		require.Nil(t, bad.Load())
	})
	t.Run("ByteRingMPSC", func(t *testing.T) {
		b, err := NewByteRing(4096, WithName("ccb"), WithFinder(finder), WithMode(ModeMPSC))
		require.NoError(t, err)
		var wg sync.WaitGroup
		var bad atomic.Value
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					err := b.TryPush([]byte("payload"))
					if !allowed(err) {
						bad.Store(err)
					}
					if errors.Is(err, ErrClosed) {
						return
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				_, err := b.TryConsumeBatch(8, func([]byte) bool { return true })
				if !allowed(err) {
					bad.Store(err)
				}
				if errors.Is(err, ErrClosed) {
					return
				}
			}
		}()
		time.Sleep(5 * time.Millisecond)
		require.NoError(t, b.Close())
		wg.Wait()
		require.Nil(t, bad.Load())
	})
}

func TestRegressionConsumeBatchPanic(t *testing.T) {
	modes := []struct {
		name string
		size uint64
		opts []RingOption
	}{
		{"SPSC", 256, []RingOption{WithMode(ModeSPSC)}},
		{"SPSCOverwrite", 1024, []RingOption{WithMode(ModeSPSC), WithOverwrite(true), WithMaxMessageSize(64)}},
		{"MPSC", 256, []RingOption{WithMode(ModeMPSC)}},
		{"MPMC", 1024, []RingOption{WithMode(ModeMPMC), WithMaxMessageSize(64)}},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewByteRing(tc.size, append([]RingOption{WithName("cbp"), WithFinder(tempFinder(t))}, tc.opts...)...)
			require.NoError(t, err)
			defer b.Close()
			for _, m := range []string{"a", "b", "c"} {
				require.NoError(t, b.TryPush([]byte(m)))
			}
			func() {
				defer func() { require.Equal(t, "boom", recover()) }()
				_, _ = b.TryConsumeBatch(10, func(m []byte) bool {
					if string(m) == "b" {
						panic("boom")
					}
					return true
				})
			}()
			// The panicking message was consumed; the ring is neither pinned nor stuck.
			got, err := b.TryPop(make([]byte, 8))
			require.NoError(t, err)
			require.Equal(t, "c", string(got))
			require.NoError(t, b.TryPush([]byte("d")))
			v, err := b.TryPeek()
			require.NoError(t, err)
			require.Equal(t, "d", string(v.Bytes()))
			v.Release()
			require.NoError(t, b.Close())
		})
	}
}

func TestRegressionCorruptedData(t *testing.T) {
	t.Run("MPMCLength", func(t *testing.T) {
		b, err := NewByteRing(1024, WithName("cl"), WithFinder(tempFinder(t)), WithMode(ModeMPMC), WithMaxMessageSize(64))
		require.NoError(t, err)
		defer b.Close()
		require.NoError(t, b.TryPush([]byte("abc")))
		base := b.slotBase(b.hdr.Head.Load() & b.mask)
		atomic.StoreUint32(byteSlotLenPtr(base), 1<<20)
		_, err = b.TryPop(make([]byte, 64))
		require.ErrorIs(t, err, ErrCorrupted)
		_, err = b.TryPop(make([]byte, 64))
		require.ErrorIs(t, err, ErrEmpty) // the corrupted slot was discarded
		require.NoError(t, b.TryPush([]byte("ok")))
		require.NoError(t, b.TryPush([]byte("abc")))
		base = b.slotBase((b.hdr.Head.Load() + 1) & b.mask)
		atomic.StoreUint32(byteSlotLenPtr(base), 1<<20)
		got, err := b.TryPopAlloc()
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
		_, err = b.TryPeek()
		require.ErrorIs(t, err, ErrCorrupted)
	})
	t.Run("SPSCFrame", func(t *testing.T) {
		b, err := NewByteRing(256, WithName("cs"), WithFinder(tempFinder(t)), WithMode(ModeSPSC))
		require.NoError(t, err)
		defer b.Close()
		require.NoError(t, b.TryPush([]byte("abc")))
		hp := spscHdrPtr(b.dataBase, b.hdr.Head.Load()&b.mask)
		*hp = packSPSCFrame(spscStateWriting, 3)
		_, err = b.TryPop(make([]byte, 64))
		require.ErrorIs(t, err, ErrCorrupted)
		*hp = packSPSCFrame(spscStateReady, 1<<20)
		_, err = b.TryPeek()
		require.ErrorIs(t, err, ErrCorrupted)
		_, err = b.TryConsumeBatch(1, func([]byte) bool { return true })
		require.ErrorIs(t, err, ErrCorrupted)
	})
	t.Run("MPSCFrame", func(t *testing.T) {
		b, err := NewByteRing(256, WithName("cm"), WithFinder(tempFinder(t)), WithMode(ModeMPSC))
		require.NoError(t, err)
		defer b.Close()
		require.NoError(t, b.TryPush([]byte("abc")))
		w0 := mpscWord0Ptr(b.dataBase, b.hdr.Head.Load()&b.mask)
		atomic.StoreUint64(w0, packMPSC(7, 32, 0))
		_, err = b.TryPop(make([]byte, 64))
		require.ErrorIs(t, err, ErrCorrupted)
		atomic.StoreUint64(w0, packMPSC(mpscStateReady, 32, 100))
		_, err = b.TryPop(make([]byte, 128))
		require.ErrorIs(t, err, ErrCorrupted)
	})
}

// --- Owner-first slot recovery (simulated crashes) ---

func TestRegressionRecoverSlotMPMC(t *testing.T) {
	opts := func(name string, finder Finder) []RingOption {
		return []RingOption{WithName(name), WithFinder(finder), WithMode(ModeMPMC), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 1})}
	}
	t.Run("ProducerDiedAfterClaim", func(t *testing.T) {
		r, err := NewRing[int64](4, opts("mp", tempFinder(t))...)
		require.NoError(t, err)
		defer r.Close()
		// Producer claimed slot 0 (owner + Tail advanced) and died before publishing.
		atomic.StoreUint64(slotOwnerPtr(r.slotBase(0)), fakeDeadToken(100))
		r.hdr.Tail.Store(1)
		_, err = r.TryPop()
		require.ErrorIs(t, err, ErrEmpty)
		require.NoError(t, r.TryPush(7))
		v, err := r.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(7), v)
		require.Equal(t, uint64(1), r.Stats().Recovered)
	})
	t.Run("ConsumerDiedAfterClaim", func(t *testing.T) {
		r, err := NewRing[int64](4, opts("mc", tempFinder(t))...)
		require.NoError(t, err)
		defer r.Close()
		require.NoError(t, r.TryPush(1))
		// Consumer claimed slot 0 (owner + Head advanced) and died before recycling it.
		atomic.StoreUint64(slotOwnerPtr(r.slotBase(0)), fakeDeadToken(100))
		r.hdr.Head.Store(1)
		for i := int64(2); i <= 5; i++ {
			require.NoError(t, r.TryPush(i), "push %d", i)
		}
		for i := int64(2); i <= 5; i++ {
			v, err := r.TryPop()
			require.NoError(t, err)
			require.Equal(t, i, v)
		}
		require.Equal(t, uint64(1), r.Stats().Recovered)
	})
	t.Run("ExplicitRecover", func(t *testing.T) {
		r, err := NewRing[int64](4, opts("me", tempFinder(t))...)
		require.NoError(t, err)
		defer r.Close()
		atomic.StoreUint64(slotOwnerPtr(r.slotBase(0)), fakeDeadToken(100))
		r.hdr.Tail.Store(1)
		n, err := r.Recover()
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.NoError(t, r.TryPush(9))
		v, err := r.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(9), v)
	})
}

func TestRegressionRecoverSlotOverwrite(t *testing.T) {
	opts := func(name string, finder Finder) []RingOption {
		return []RingOption{WithName(name), WithFinder(finder), WithOverwrite(true), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 1})}
	}
	dead := fakeDeadToken(100)
	t.Run("ReadingRedelivered", func(t *testing.T) {
		finder := tempFinder(t)
		p, err := NewRing[int64](4, opts("or", finder)...)
		require.NoError(t, err)
		defer p.Close()
		require.NoError(t, p.TryPush(11))
		require.NoError(t, p.TryPush(22))
		base := p.slotBase(0)
		atomic.StoreUint64(slotSeqPtr(base), 0*4+slotStateReading)
		atomic.StoreUint64(slotOwnerPtr(base), dead)
		c, err := AttachRing[int64](WithName("or"), WithFinder(finder), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 1}))
		require.NoError(t, err)
		defer c.Close()
		v, err := c.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(11), v)
		v, err = c.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(22), v)
	})
	t.Run("EvictingCompleted", func(t *testing.T) {
		r, err := NewRing[int64](4, opts("oe", tempFinder(t))...)
		require.NoError(t, err)
		defer r.Close()
		for i := int64(1); i <= 4; i++ {
			require.NoError(t, r.TryPush(i))
		}
		base := r.slotBase(0)
		atomic.StoreUint64(slotSeqPtr(base), 0*4+slotStateEvicting)
		atomic.StoreUint64(slotOwnerPtr(base), dead)
		require.NoError(t, r.TryPush(5))
		for i := int64(2); i <= 5; i++ {
			v, err := r.TryPop()
			require.NoError(t, err)
			require.Equal(t, i, v)
		}
		require.Equal(t, uint64(1), r.Stats().Dropped)
	})
	t.Run("ReadyPublished", func(t *testing.T) {
		r, err := NewRing[int64](4, opts("op", tempFinder(t))...)
		require.NoError(t, err)
		defer r.Close()
		base := r.slotBase(0)
		*r.valPtr(base) = 77
		atomic.StoreUint64(slotSeqPtr(base), 0*4+slotStateReady)
		atomic.StoreUint64(slotOwnerPtr(base), dead)
		require.NoError(t, r.TryPush(88))
		v, err := r.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(77), v)
		v, err = r.TryPop()
		require.NoError(t, err)
		require.Equal(t, int64(88), v)
	})
}

// --- MPSC journals ---

func newMPSCForJournal(t *testing.T, name string) *ByteRing {
	t.Helper()
	b, err := NewByteRing(256, WithName(name), WithFinder(tempFinder(t)), WithMode(ModeMPSC),
		WithRecoveryConfig(RecoveryConfig{CheckThreshold: 1, MaxWorkers: 8}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// advanceMPSC moves Head == Tail forward by n 32-byte frames.
func advanceMPSC(t *testing.T, b *ByteRing, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		require.NoError(t, b.TryPush(make([]byte, 16)))
		_, err := b.TryPop(make([]byte, 16))
		require.NoError(t, err)
	}
}

func requireMPSCWorks(t *testing.T, b *ByteRing) {
	t.Helper()
	for i := 0; i < 12; i++ {
		require.NoError(t, b.TryPush([]byte{byte(i), 1, 2}))
		got, err := b.TryPop(make([]byte, 16))
		require.NoError(t, err)
		require.Equal(t, []byte{byte(i), 1, 2}, got)
	}
}

func TestRegressionMPSCProducerJournal(t *testing.T) {
	const deadSlot = 7
	t.Run("HoleAtHead", func(t *testing.T) {
		b := newMPSCForJournal(t, "pj")
		e := &b.worker.table[deadSlot-1]
		e.Token.Store(fakeDeadToken(deadSlot)) // registered, but its liveness lock is free
		tail := b.hdr.Tail.Load()
		e.ClaimPos.Store(tail)
		e.ClaimSize.Store(32)
		b.hdr.Tail.Store(tail + 32) // died right after the Tail CAS
		_, err := b.TryPop(make([]byte, 16))
		require.ErrorIs(t, err, ErrEmpty)
		require.Equal(t, uint64(0), e.ClaimSize.Load())
		require.Equal(t, uint64(1), b.Stats().Recovered)
		requireMPSCWorks(t, b)
	})
	t.Run("HoleAcrossWrap", func(t *testing.T) {
		b := newMPSCForJournal(t, "pjw")
		advanceMPSC(t, b, 7) // offset 224, 32 bytes before the wrap
		e := &b.worker.table[deadSlot-1]
		e.Token.Store(fakeDeadToken(deadSlot))
		tail := b.hdr.Tail.Load()
		require.Equal(t, uint64(224), tail&b.mask)
		e.ClaimPos.Store(tail)
		e.ClaimSize.Store(32 + 48) // padding + 48-byte frame
		b.hdr.Tail.Store(tail + 80)
		_, err := b.TryPop(make([]byte, 16))
		require.ErrorIs(t, err, ErrEmpty)
		require.Equal(t, tail+80, b.hdr.Head.Load())
		requireMPSCWorks(t, b)
	})
	t.Run("HoleAfterPadding", func(t *testing.T) {
		b := newMPSCForJournal(t, "pjp")
		advanceMPSC(t, b, 7)
		e := &b.worker.table[deadSlot-1]
		e.Token.Store(fakeDeadToken(deadSlot))
		tail := b.hdr.Tail.Load()
		e.ClaimPos.Store(tail)
		e.ClaimSize.Store(80)
		atomic.StoreUint64(mpscWord0Ptr(b.dataBase, tail&b.mask), packMPSC(mpscStatePadding, 32, 0))
		b.hdr.Tail.Store(tail + 80)
		_, err := b.TryPop(make([]byte, 16))
		require.ErrorIs(t, err, ErrEmpty)
		require.Equal(t, tail+80, b.hdr.Head.Load())
		requireMPSCWorks(t, b)
	})
	t.Run("WritingOwnerDead", func(t *testing.T) {
		b := newMPSCForJournal(t, "pjd")
		tok := fakeDeadToken(deadSlot)
		b.worker.table[deadSlot-1].Token.Store(tok)
		tail := b.hdr.Tail.Load()
		off := tail & b.mask
		atomic.StoreUint64(mpscWord1Ptr(b.dataBase, off), tok)
		atomic.StoreUint64(mpscWord0Ptr(b.dataBase, off), packMPSC(mpscStateWriting, 32, 0))
		b.hdr.Tail.Store(tail + 32)
		_, err := b.TryPop(make([]byte, 16))
		require.ErrorIs(t, err, ErrEmpty)
		require.Equal(t, uint64(1), b.Stats().Recovered)
		requireMPSCWorks(t, b)
	})
	t.Run("LiveClaimWaits", func(t *testing.T) {
		b := newMPSCForJournal(t, "pjl")
		own := b.worker.entry() // the claim belongs to a live handle
		tail := b.hdr.Tail.Load()
		own.ClaimPos.Store(tail)
		own.ClaimSize.Store(32)
		b.hdr.Tail.Store(tail + 32)
		for i := 0; i < 10; i++ {
			_, err := b.TryPop(make([]byte, 16))
			require.ErrorIs(t, err, ErrEmpty)
		}
		require.Equal(t, uint64(0), b.Stats().Recovered)
		// The "live producer" finally writes its frame.
		atomic.StoreUint64(mpscWord0Ptr(b.dataBase, tail&b.mask), packMPSC(mpscStateSkipped, 32, 0))
		own.ClaimSize.Store(0)
		requireMPSCWorks(t, b)
	})
	t.Run("ColdRepair", func(t *testing.T) {
		finder := tempFinder(t)
		opts := []RingOption{WithName("pjc"), WithFinder(finder), WithMode(ModeMPSC), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 8})}
		b, err := NewByteRing(256, opts...)
		require.NoError(t, err)
		require.NoError(t, b.TryPush([]byte("keep")))
		tail := b.hdr.Tail.Load()
		e := &b.worker.table[deadSlot-1]
		e.Token.Store(fakeDeadToken(deadSlot))
		e.ClaimPos.Store(tail)
		e.ClaimSize.Store(32)
		b.hdr.Tail.Store(tail + 32)
		require.NoError(t, b.Close())

		// Re-open alone: cold repair fabricates the hole and keeps the valid frame.
		b2, err := NewByteRing(256, opts...)
		require.NoError(t, err)
		defer b2.Close()
		got, err := b2.TryPopAlloc()
		require.NoError(t, err)
		require.Equal(t, "keep", string(got))
		_, err = b2.TryPop(make([]byte, 16))
		require.ErrorIs(t, err, ErrEmpty)
		require.GreaterOrEqual(t, b2.Stats().Recovered, uint64(1))
		requireMPSCWorks(t, b2)
	})
}

func TestRegressionMPSCConsumerJournal(t *testing.T) {
	finder := tempFinder(t)
	p, err := NewByteRing(256, WithName("cj"), WithFinder(finder), WithMode(ModeMPSC))
	require.NoError(t, err)
	defer p.Close()
	require.NoError(t, p.TryPush([]byte("a")))
	require.NoError(t, p.TryPush([]byte("b")))

	// A consumer crashed half-way through clearing frame "a" (Word0 already zeroed).
	h := p.hdr.Head.Load()
	p.hdr.ConsClaimPos.Store(h)
	p.hdr.ConsClaimSize.Store(32)
	atomic.StoreUint64(mpscWord0Ptr(p.dataBase, h&p.mask), 0)
	p.hdr.ConsumerOwner.Store(fakeDeadToken(100))

	c, err := AttachByteRing(WithName("cj"), WithFinder(finder))
	require.NoError(t, err)
	defer c.Close()
	got, err := c.TryPopAlloc()
	require.NoError(t, err)
	require.Equal(t, "b", string(got))
	require.Equal(t, uint64(0), c.hdr.ConsClaimSize.Load())
	require.GreaterOrEqual(t, c.Stats().Recovered, uint64(2)) // role takeover + journal
}

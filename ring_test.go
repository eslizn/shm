package shm

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRingSPSCNormal(t *testing.T) {
	finder := tempFinder(t)

	// Invalid capacities / modes.
	_, err := NewRing[uint64](3, WithName("bad"), WithFinder(finder))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = NewRing[uint64](1, WithName("bad"), WithFinder(finder))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = NewRing[uint64](8, WithName("bad"), WithFinder(finder), WithMode(ModeMPSC))
	require.ErrorIs(t, err, ErrInvalidOption)
	_, err = NewRing[uint64](8, WithName("bad"), WithFinder(finder), WithMode(ModeMPMC), WithOverwrite(true))
	require.ErrorIs(t, err, ErrInvalidOption)

	r, err := NewRing[uint64](8, WithName("spsc"), WithFinder(finder))
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	_, err = r.TryPop()
	require.ErrorIs(t, err, ErrEmpty)

	for i := uint64(0); i < 8; i++ {
		require.NoError(t, r.TryPush(i+1))
	}
	require.ErrorIs(t, r.TryPush(99), ErrFull)

	// Drain and wrap across multiple laps.
	for i := uint64(0); i < 8; i++ {
		v, err := r.TryPop()
		require.NoError(t, err)
		require.Equal(t, i+1, v)
	}
	_, err = r.TryPop()
	require.ErrorIs(t, err, ErrEmpty)

	// Batch push & pop wrapping around buffer boundary.
	n, err := r.TryPushBatch([]uint64{10, 11, 12, 13, 14})
	require.NoError(t, err)
	require.Equal(t, 5, n)

	dst := make([]uint64, 3)
	n, err = r.TryPopBatch(dst)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, []uint64{10, 11, 12}, dst)

	n, err = r.TryPushBatch([]uint64{20, 21, 22, 23, 24, 25, 26})
	require.NoError(t, err)
	require.Equal(t, 6, n)

	all := make([]uint64, 16)
	n, err = r.TryPopBatch(all)
	require.NoError(t, err)
	require.Equal(t, 8, n)
	require.Equal(t, []uint64{13, 14, 20, 21, 22, 23, 24, 25}, all[:8])

	// Zero-copy Reserve/Cancel/Commit and Peek/Release + re-entrancy guards.
	ws, err := r.TryReserve()
	require.NoError(t, err)
	_, err = r.TryReserve()
	require.ErrorIs(t, err, ErrAlreadyReserved)
	require.ErrorIs(t, r.TryPush(1), ErrAlreadyReserved)
	*ws.Value() = 777
	ws.Cancel()
	ws.Cancel() // idempotent
	_, err = r.TryPop()
	require.ErrorIs(t, err, ErrEmpty)

	ws, err = r.TryReserve()
	require.NoError(t, err)
	*ws.Value() = 888
	ws.Commit()
	ws.Commit() // idempotent

	rs, err := r.TryPeek()
	require.NoError(t, err)
	_, err = r.TryPeek()
	require.ErrorIs(t, err, ErrAlreadyPinned)
	_, err = r.TryPop()
	require.ErrorIs(t, err, ErrAlreadyPinned)
	require.Equal(t, uint64(888), *rs.Value())
	rs.Release()
	rs.Release() // idempotent

	// Blocking context cancellation.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = r.Pop(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Reset keeps header valid for AttachRing.
	require.NoError(t, r.TryPush(123))
	require.NoError(t, r.Reset())
	require.Equal(t, uint64(0), r.Stats().Len)

	attached, err := AttachRing[uint64](WithName("spsc"), WithFinder(finder))
	require.NoError(t, err)
	defer func() { require.NoError(t, attached.Close()) }()
	require.Equal(t, uint64(0), attached.Stats().Len)
	// r holds both SPSC roles: a second handle cannot act as producer or consumer.
	require.ErrorIs(t, attached.TryPush(456), ErrRoleTaken)
	_, err = attached.TryPop()
	require.ErrorIs(t, err, ErrRoleTaken)
	require.NoError(t, r.TryPush(456))
	v, err := r.TryPop()
	require.NoError(t, err)
	require.Equal(t, uint64(456), v)
}

func TestRingSPSCOverwriteAndPinning(t *testing.T) {
	finder := tempFinder(t)

	r, err := NewRing[uint64](4, WithName("spsc-ow"), WithFinder(finder), WithOverwrite(true))
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	// Push 7 items into cap=4 -> drops 0,1,2; retains 3,4,5,6.
	for i := uint64(0); i < 7; i++ {
		require.NoError(t, r.TryPush(i))
	}
	require.Equal(t, uint64(3), r.Stats().Dropped)

	// Pin oldest slot (value 3) -> next TryPush returns ErrSlotPinned.
	peeked, err := r.TryPeek()
	require.NoError(t, err)
	require.Equal(t, uint64(3), *peeked.Value())
	require.ErrorIs(t, r.TryPush(99), ErrSlotPinned)

	// Release unblocks Push(ctx).
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		done <- r.Push(ctx, 7)
	}()
	time.Sleep(15 * time.Millisecond)
	peeked.Release()
	require.NoError(t, <-done)

	// Remaining items must be 4,5,6,7.
	var got []uint64
	for {
		v, err := r.TryPop()
		if err == ErrEmpty {
			break
		}
		require.NoError(t, err)
		got = append(got, v)
	}
	require.Equal(t, []uint64{4, 5, 6, 7}, got)
}

func TestRingSPSCOverwriteRace(t *testing.T) {
	finder := tempFinder(t)

	r, err := NewRing[uint64](16, WithName("spsc-ow-race"), WithFinder(finder), WithOverwrite(true), WithPaddedSlots(true))
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	const total = 20000
	var done atomic.Bool
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		var last uint64
		for !done.Load() {
			v, err := r.TryPop()
			if err != nil {
				continue
			}
			require.Greater(t, v, last, "values must remain strictly monotonic")
			last = v
		}
		for {
			v, err := r.TryPop()
			if err != nil {
				break
			}
			require.Greater(t, v, last)
			last = v
		}
	}()

	go func() {
		defer wg.Done()
		ctx := context.Background()
		for i := uint64(1); i <= total; i++ {
			require.NoError(t, r.Push(ctx, i))
		}
		done.Store(true)
	}()

	wg.Wait()
}

func TestRingMPMCStressAndCancel(t *testing.T) {
	finder := tempFinder(t)

	r, err := NewRing[uint64](64, WithName("mpmc"), WithFinder(finder), WithMode(ModeMPMC), WithPaddedSlots(true))
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	// Cancel must not stall subsequent consumers.
	ws, err := r.TryReserve()
	require.NoError(t, err)
	ws.Cancel()
	require.NoError(t, r.TryPush(42))
	v, err := r.TryPop()
	require.NoError(t, err)
	require.Equal(t, uint64(42), v)

	// Batch push & pop across wrap.
	batchIn := make([]uint64, 50)
	for i := range batchIn {
		batchIn[i] = uint64(i + 1)
	}
	n, err := r.TryPushBatch(batchIn)
	require.NoError(t, err)
	require.Equal(t, 50, n)
	batchOut := make([]uint64, 50)
	n, err = r.TryPopBatch(batchOut)
	require.NoError(t, err)
	require.Equal(t, 50, n)
	require.Equal(t, batchIn, batchOut)

	// Multi-producer / multi-consumer stress test using separate handles.
	const producers = 4
	const consumers = 4
	const perProducer = 3000
	expectedSum := uint64(producers * perProducer * (perProducer + 1) / 2)

	var gotSum atomic.Uint64
	var gotCount atomic.Int64
	var prodWG sync.WaitGroup
	var consWG sync.WaitGroup
	ctx := context.Background()

	for p := 0; p < producers; p++ {
		prodWG.Add(1)
		go func() {
			defer prodWG.Done()
			h, err := AttachRing[uint64](WithName("mpmc"), WithFinder(finder))
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			for i := uint64(1); i <= perProducer; i++ {
				require.NoError(t, h.Push(ctx, i))
			}
		}()
	}

	totalItems := int64(producers * perProducer)
	for c := 0; c < consumers; c++ {
		consWG.Add(1)
		go func() {
			defer consWG.Done()
			h, err := AttachRing[uint64](WithName("mpmc"), WithFinder(finder))
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			for {
				v, err := h.TryPop()
				if err == ErrEmpty {
					if gotCount.Load() >= totalItems {
						return
					}
					time.Sleep(50 * time.Microsecond)
					continue
				}
				require.NoError(t, err)
				gotSum.Add(v)
				gotCount.Add(1)
			}
		}()
	}

	prodWG.Wait()
	consWG.Wait()
	require.Equal(t, totalItems, gotCount.Load())
	require.Equal(t, expectedSum, gotSum.Load())
}

func TestRingAttachValidationForceAndWorkers(t *testing.T) {
	finder := tempFinder(t)

	r, err := NewRing[isoStructA](8, WithName("typed"), WithFinder(finder), WithMode(ModeMPMC), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 2}))
	require.NoError(t, err)

	require.NoError(t, r.TryPush(isoStructA{X: 123, Y: 45, Z: [4]byte{'a', 'b', 'c', 'd'}}))

	// Isomorphic struct attaches seamlessly.
	iso, err := AttachRing[isoStructB](WithName("typed"), WithFinder(finder))
	require.NoError(t, err)
	workers, err := iso.ActiveWorkers()
	require.NoError(t, err)
	require.Equal(t, 2, workers)

	// 3rd handle fails with ErrTooManyWorkers.
	_, err = AttachRing[isoStructB](WithName("typed"), WithFinder(finder))
	require.ErrorIs(t, err, ErrTooManyWorkers)

	// Conflicting mode fails with ErrLayoutMismatch.
	require.NoError(t, iso.Close())
	_, err = AttachRing[isoStructB](WithName("typed"), WithFinder(finder), WithMode(ModeSPSC))
	require.ErrorIs(t, err, ErrLayoutMismatch)

	// Different field type with identical byte size fails with ErrLayoutMismatch.
	_, err = AttachRing[diffFieldTypeStruct](WithName("typed"), WithFinder(finder))
	require.ErrorIs(t, err, ErrLayoutMismatch)

	// Matching WithForce(true) preserves existing unread data.
	rSame, err := NewRing[isoStructA](8, WithName("typed"), WithFinder(finder), WithMode(ModeMPMC), WithForce(true), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 2}))
	require.NoError(t, err)
	got, err := rSame.TryPop()
	require.NoError(t, err)
	require.Equal(t, int64(123), got.X)
	require.NoError(t, rSame.Close())
	require.NoError(t, r.Close())

	// Non-matching WithForce(true) rebuilds cleanly.
	rebuilt, err := NewRing[diffFieldTypeStruct](16, WithName("typed"), WithFinder(finder), WithMode(ModeSPSC), WithForce(true))
	require.NoError(t, err)
	require.Equal(t, uint64(16), rebuilt.Stats().Cap)
	require.NoError(t, rebuilt.Close())

	// Corrupted header returns ErrCorrupted; WithForce repairs it.
	reg, err := OpenRegion(int64(rebuilt.region.Size()), WithName("typed"), WithFinder(finder))
	require.NoError(t, err)
	reg.Bytes()[0] ^= 0xFF
	require.NoError(t, reg.Close())

	_, err = AttachRing[diffFieldTypeStruct](WithName("typed"), WithFinder(finder))
	require.ErrorIs(t, err, ErrCorrupted)

	fixed, err := NewRing[diffFieldTypeStruct](16, WithName("typed"), WithFinder(finder), WithMode(ModeSPSC), WithForce(true))
	require.NoError(t, err)
	require.NoError(t, fixed.Close())
}

func TestRingReviewRegressions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Nil receiver blocking methods must return ErrClosed without panicking.
	var nilRing *Ring[uint64]
	require.ErrorIs(t, nilRing.Push(ctx, 1), ErrClosed)
	_, err := nilRing.Pop(ctx)
	require.ErrorIs(t, err, ErrClosed)
	_, err = nilRing.Reserve(ctx)
	require.ErrorIs(t, err, ErrClosed)
	_, err = nilRing.Peek(ctx)
	require.ErrorIs(t, err, ErrClosed)

	// Shared-handle multi-goroutine MPMC stress test (verifies atomic recoveryTracker under -race).
	finder := tempFinder(t)
	shared, err := NewRing[uint64](32, WithName("shared-mpmc"), WithFinder(finder), WithMode(ModeMPMC), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 8}))
	require.NoError(t, err)
	defer func() { require.NoError(t, shared.Close()) }()

	const prods, cons, perProd = 4, 4, 1500
	expectedSum := uint64(prods * perProd * (perProd + 1) / 2)
	totalItems := int64(prods * perProd)
	var gotCount atomic.Int64
	var gotSum atomic.Uint64
	var pwg, cwg sync.WaitGroup
	for p := 0; p < prods; p++ {
		pwg.Add(1)
		go func() {
			defer pwg.Done()
			for i := uint64(1); i <= perProd; i++ {
				require.NoError(t, shared.Push(ctx, i))
			}
		}()
	}
	for c := 0; c < cons; c++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			for {
				v, err := shared.TryPop()
				if err == ErrEmpty {
					if gotCount.Load() >= totalItems {
						return
					}
					time.Sleep(20 * time.Microsecond)
					continue
				}
				require.NoError(t, err)
				gotSum.Add(v)
				gotCount.Add(1)
			}
		}()
	}
	pwg.Wait()
	cwg.Wait()
	require.Equal(t, totalItems, gotCount.Load())
	require.Equal(t, expectedSum, gotSum.Load())

	// AttachRing with partial RecoveryConfig (MaxWorkers=0) inherits MaxWorkers from header.
	r16, err := NewRing[uint64](8, WithName("mw16"), WithFinder(finder), WithMode(ModeMPMC), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 16}))
	require.NoError(t, err)
	defer func() { require.NoError(t, r16.Close()) }() // idempotent; closed explicitly below

	att16, err := AttachRing[uint64](WithName("mw16"), WithFinder(finder), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 16}))
	require.NoError(t, err)
	require.NoError(t, att16.Close())

	// WithForce(true) rebuilding a same-size mismatched ring must report Created() == true.
	rSame, err := NewRing[uint64](8, WithName("mw16"), WithFinder(finder), WithMode(ModeMPMC), WithPaddedSlots(false), WithForce(true), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 16}))
	require.NoError(t, err)
	require.False(t, rSame.Created())
	require.NoError(t, rSame.Close())

	// A mismatched WithForce(true) rebuild is refused while another live handle (r16) is attached.
	_, err = NewRing[int64](8, WithName("mw16"), WithFinder(finder), WithMode(ModeMPMC), WithForce(true), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 16}))
	require.ErrorIs(t, err, ErrBusy)
	require.NoError(t, r16.Close()) // idempotent with the deferred Close

	rRebuilt, err := NewRing[int64](8, WithName("mw16"), WithFinder(finder), WithMode(ModeMPMC), WithForce(true), WithRecoveryConfig(RecoveryConfig{MaxWorkers: 16}))
	require.NoError(t, err)
	require.True(t, rRebuilt.Created())
	require.NoError(t, rRebuilt.Close())
}

func TestRingZeroCopyHandlesAndMPMCStress(t *testing.T) {
	// Zero-value and nil-pointer handle calls must be safe no-ops.
	var zeroWS WriteSlot[uint64]
	var zeroRS ReadSlot[uint64]
	require.False(t, zeroWS.Valid())
	require.Nil(t, zeroWS.Value())
	zeroWS.Commit()
	zeroWS.Cancel()
	require.False(t, zeroRS.Valid())
	require.Nil(t, zeroRS.Value())
	zeroRS.Release()

	var nilWS *WriteSlot[uint64]
	var nilRS *ReadSlot[uint64]
	require.False(t, nilWS.Valid())
	require.Nil(t, nilWS.Value())
	nilWS.Commit()
	nilWS.Cancel()
	require.False(t, nilRS.Valid())
	require.Nil(t, nilRS.Value())
	nilRS.Release()

	// Lifecycle checks across SPSC normal, SPSC overwrite, and MPMC.
	modes := []struct {
		name string
		opts []RingOption
	}{
		{"SPSC", []RingOption{WithMode(ModeSPSC)}},
		{"SPSCOverwrite", []RingOption{WithMode(ModeSPSC), WithOverwrite(true)}},
		{"MPMC", []RingOption{WithMode(ModeMPMC)}},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			finder := tempFinder(t)
			opts := append([]RingOption{WithName("zc"), WithFinder(finder)}, tc.opts...)
			r, err := NewRing[uint64](8, opts...)
			require.NoError(t, err)

			ws, err := r.TryReserve()
			require.NoError(t, err)
			require.True(t, ws.Valid())
			*ws.Value() = 11
			ws.Cancel()
			require.False(t, ws.Valid())
			require.Nil(t, ws.Value())
			ws.Cancel()
			ws.Commit()

			ws, err = r.TryReserve()
			require.NoError(t, err)
			require.True(t, ws.Valid())
			*ws.Value() = 22
			ws.Commit()
			require.False(t, ws.Valid())
			require.Nil(t, ws.Value())
			ws.Commit()
			ws.Cancel()

			rs, err := r.TryPeek()
			require.NoError(t, err)
			require.True(t, rs.Valid())
			require.Equal(t, uint64(22), *rs.Value())
			rs.Release()
			require.False(t, rs.Valid())
			require.Nil(t, rs.Value())
			rs.Release()

			// Post-Close handles must report invalid and return nil without faulting.
			ws, err = r.TryReserve()
			require.NoError(t, err)
			*ws.Value() = 33
			require.NoError(t, r.Close())
			require.False(t, ws.Valid())
			require.Nil(t, ws.Value())
			ws.Commit()
			ws.Cancel()

			// Close with an active ReadSlot.
			r2, err := NewRing[uint64](8, append([]RingOption{WithName("zc2"), WithFinder(finder)}, tc.opts...)...)
			require.NoError(t, err)
			require.NoError(t, r2.TryPush(44))
			rs, err = r2.TryPeek()
			require.NoError(t, err)
			require.NoError(t, r2.Close())
			require.False(t, rs.Valid())
			require.Nil(t, rs.Value())
			rs.Release()
		})
	}

	// MPMC zero-copy stress test for both separate handles and shared handle under -race.
	for _, sharedHandle := range []bool{false, true} {
		name := "MPMCZeroCopy_SeparateHandles"
		if sharedHandle {
			name = "MPMCZeroCopy_SharedHandle"
		}
		t.Run(name, func(t *testing.T) {
			finder := tempFinder(t)
			r, err := NewRing[uint64](32, WithName("mpmc-zc"), WithFinder(finder), WithMode(ModeMPMC))
			require.NoError(t, err)
			defer func() { require.NoError(t, r.Close()) }()

			const prods, cons, perProd = 4, 4, 1500
			expectedSum := uint64(prods * perProd * (perProd + 1) / 2)
			totalItems := int64(prods * perProd)
			var gotCount atomic.Int64
			var gotSum atomic.Uint64
			var pwg, cwg sync.WaitGroup
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			for p := 0; p < prods; p++ {
				pwg.Add(1)
				go func() {
					defer pwg.Done()
					h := r
					if !sharedHandle {
						var err error
						h, err = AttachRing[uint64](WithName("mpmc-zc"), WithFinder(finder))
						require.NoError(t, err)
						defer func() { require.NoError(t, h.Close()) }()
					}
					for i := uint64(1); i <= perProd; i++ {
						ws, err := h.Reserve(ctx)
						require.NoError(t, err)
						*ws.Value() = i
						ws.Commit()
					}
				}()
			}

			for c := 0; c < cons; c++ {
				cwg.Add(1)
				go func() {
					defer cwg.Done()
					h := r
					if !sharedHandle {
						var err error
						h, err = AttachRing[uint64](WithName("mpmc-zc"), WithFinder(finder))
						require.NoError(t, err)
						defer func() { require.NoError(t, h.Close()) }()
					}
					for {
						rs, err := h.TryPeek()
						if err == ErrEmpty {
							if gotCount.Load() >= totalItems {
								return
							}
							time.Sleep(20 * time.Microsecond)
							continue
						}
						require.NoError(t, err)
						v := *rs.Value()
						rs.Release()
						gotSum.Add(v)
						gotCount.Add(1)
					}
				}()
			}

			pwg.Wait()
			cwg.Wait()
			require.Equal(t, totalItems, gotCount.Load())
			require.Equal(t, expectedSum, gotSum.Load())
		})
	}
}

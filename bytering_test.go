package shm

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestByteRingAllModesCommon(t *testing.T) {
	cases := []struct {
		name string
		size uint64
		opts []RingOption
	}{
		{"SPSC", 4096, []RingOption{WithMode(ModeSPSC)}},
		{"SPSCOverwrite", 16384, []RingOption{WithMode(ModeSPSC), WithOverwrite(true), WithMaxMessageSize(2048)}},
		{"MPSC", 4096, []RingOption{WithMode(ModeMPSC)}},
		{"MPMC", 16384, []RingOption{WithMode(ModeMPMC), WithMaxMessageSize(2048)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			finder := tempFinder(t)
			opts := append([]RingOption{WithName("br"), WithFinder(finder)}, tc.opts...)
			br, err := NewByteRing(tc.size, opts...)
			require.NoError(t, err)
			defer func() { require.NoError(t, br.Close()) }()

			// Empty read.
			_, err = br.TryPop(make([]byte, 64))
			require.ErrorIs(t, err, ErrEmpty)

			// Reject negative reserve & oversized message.
			_, err = br.TryReserve(-1)
			require.ErrorIs(t, err, ErrInvalidSize)
			tooBig := make([]byte, br.MaxMessageSize()+1)
			require.ErrorIs(t, br.TryPush(tooBig), ErrMessageTooLarge)

			// 0-byte empty message supported.
			require.NoError(t, br.TryPush([]byte{}))
			out, err := br.TryPop(make([]byte, 16))
			require.NoError(t, err)
			require.Empty(t, out)

			// Odd sizes + ErrBufferTooSmall must not consume the message.
			payload := bytes.Repeat([]byte("z"), 137)
			require.NoError(t, br.TryPush(payload))
			_, err = br.TryPop(make([]byte, 10))
			require.ErrorIs(t, err, ErrBufferTooSmall)
			got, err := br.TryPop(make([]byte, 256))
			require.NoError(t, err)
			require.Equal(t, payload, got)

			// Zero-copy Reserve + CommitLen (smaller than reserved size) keeps alignment intact.
			wr, err := br.TryReserve(512)
			require.NoError(t, err)
			copy(wr.Bytes(), []byte("trimmed-msg"))
			require.NoError(t, wr.CommitLen(len("trimmed-msg")))
			require.NoError(t, br.TryPush([]byte("next-msg")))

			got1, err := br.TryPopAlloc()
			require.NoError(t, err)
			require.Equal(t, "trimmed-msg", string(got1))
			got2, err := br.TryPopAlloc()
			require.NoError(t, err)
			require.Equal(t, "next-msg", string(got2))

			// Reserve + Cancel must not emit a message or stall consumers.
			wr, err = br.TryReserve(64)
			require.NoError(t, err)
			wr.Cancel()
			require.NoError(t, br.TryPush([]byte("after-cancel")))
			got3, err := br.TryPopAlloc()
			require.NoError(t, err)
			require.Equal(t, "after-cancel", string(got3))

			// TryPushBatch / TryPopBatch / TryConsumeBatch with early stop.
			msgs := [][]byte{[]byte("m1"), []byte("m2"), []byte("m3"), []byte("m4")}
			wn, err := br.TryPushBatch(msgs)
			require.NoError(t, err)
			require.Equal(t, 4, wn)

			var consumed []string
			cn, err := br.TryConsumeBatch(4, func(msg []byte) bool {
				consumed = append(consumed, string(msg))
				return len(consumed) < 2
			})
			require.NoError(t, err)
			require.Equal(t, 2, cn)
			require.Equal(t, []string{"m1", "m2"}, consumed)

			rest, err := br.TryPopBatch(10)
			require.NoError(t, err)
			require.Len(t, rest, 2)
			require.Equal(t, "m3", string(rest[0]))
			require.Equal(t, "m4", string(rest[1]))

			// AttachByteRing auto-discovery.
			att, err := AttachByteRing(WithName("br"), WithFinder(finder))
			require.NoError(t, err)
			require.Equal(t, br.MaxMessageSize(), att.MaxMessageSize())
			if tc.name == "SPSC" || tc.name == "SPSCOverwrite" {
				// br already holds the exclusive SPSC producer role.
				require.ErrorIs(t, att.TryPush([]byte("via-attach")), ErrRoleTaken)
				require.NoError(t, br.TryPush([]byte("via-attach")))
			} else {
				require.NoError(t, att.TryPush([]byte("via-attach")))
			}
			// br holds the consumer role (SPSC/MPSC): the attached handle cannot consume.
			if tc.name != "MPMC" {
				_, err = att.TryPop(make([]byte, 64))
				require.ErrorIs(t, err, ErrRoleTaken)
			}
			gotAtt, err := br.TryPopAlloc()
			require.NoError(t, err)
			require.Equal(t, "via-attach", string(gotAtt))
			require.NoError(t, att.Close())

			// Variable-length wrap boundary test at MaxMessageSize().
			if tc.name == "SPSC" || tc.name == "MPSC" {
				big := bytes.Repeat([]byte{0xAB}, br.MaxMessageSize())
				// Move cursor near cap/2 and verify big message still fits on empty queue.
				half := bytes.Repeat([]byte{0xCD}, br.MaxMessageSize()-32)
				require.NoError(t, br.TryPush(half))
				_, err = br.TryPopAlloc()
				require.NoError(t, err)
				require.NoError(t, br.TryPush(big))
				gotBig, err := br.TryPopAlloc()
				require.NoError(t, err)
				require.Equal(t, big, gotBig)
			}
		})
	}
}

func TestByteRingMPSCStress(t *testing.T) {
	finder := tempFinder(t)
	br, err := NewByteRing(1<<16, WithName("br-mpsc"), WithFinder(finder), WithMode(ModeMPSC))
	require.NoError(t, err)
	defer func() { require.NoError(t, br.Close()) }()

	const producers = 4
	const perProducer = 1500
	totalMsgs := producers * perProducer
	expected := make(map[uint64]bool, totalMsgs)
	for p := 0; p < producers; p++ {
		for i := 0; i < perProducer; i++ {
			id := uint64(p*perProducer + i)
			expected[id] = false
		}
	}

	var wg sync.WaitGroup
	ctx := context.Background()
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(pid int) {
			defer wg.Done()
			h, err := AttachByteRing(WithName("br-mpsc"), WithFinder(finder))
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			buf := make([]byte, 128)
			for i := 0; i < perProducer; i++ {
				id := uint64(pid*perProducer + i)
				size := 8 + (i % 97)
				binary.LittleEndian.PutUint64(buf[:8], id)
				require.NoError(t, h.Push(ctx, buf[:size]))
			}
		}(p)
	}

	dst := make([]byte, 256)
	for got := 0; got < totalMsgs; got++ {
		msg, err := br.Pop(ctx, dst)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(msg), 8)
		id := binary.LittleEndian.Uint64(msg[:8])
		seen, ok := expected[id]
		require.True(t, ok)
		require.False(t, seen)
		expected[id] = true
	}
	wg.Wait()
}

func TestByteRingMPMCStress(t *testing.T) {
	finder := tempFinder(t)
	br, err := NewByteRing(1<<16, WithName("br-mpmc"), WithFinder(finder), WithMode(ModeMPMC), WithMaxMessageSize(256))
	require.NoError(t, err)
	defer func() { require.NoError(t, br.Close()) }()

	const producers = 4
	const consumers = 4
	const perProducer = 1000
	totalMsgs := int64(producers * perProducer)
	var expectedSum uint64
	for i := uint64(1); i <= perProducer; i++ {
		expectedSum += i * producers
	}

	var gotCount atomic.Int64
	var gotSum atomic.Uint64
	var pwg, cwg sync.WaitGroup
	ctx := context.Background()

	for p := 0; p < producers; p++ {
		pwg.Add(1)
		go func() {
			defer pwg.Done()
			h, err := AttachByteRing(WithName("br-mpmc"), WithFinder(finder))
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			var buf [16]byte
			for i := uint64(1); i <= perProducer; i++ {
				binary.LittleEndian.PutUint64(buf[:8], i)
				require.NoError(t, h.Push(ctx, buf[:8+(i%9)]))
			}
		}()
	}

	for c := 0; c < consumers; c++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			h, err := AttachByteRing(WithName("br-mpmc"), WithFinder(finder))
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			var dst [256]byte
			for {
				msg, err := h.TryPop(dst[:])
				if err == ErrEmpty {
					if gotCount.Load() >= totalMsgs {
						return
					}
					time.Sleep(50 * time.Microsecond)
					continue
				}
				require.NoError(t, err)
				gotSum.Add(binary.LittleEndian.Uint64(msg[:8]))
				gotCount.Add(1)
			}
		}()
	}

	pwg.Wait()
	cwg.Wait()
	require.Equal(t, totalMsgs, gotCount.Load())
	require.Equal(t, expectedSum, gotSum.Load())
}

func TestByteRingReviewRegressions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Nil receiver blocking methods must return ErrClosed without panicking.
	var nilBR *ByteRing
	require.ErrorIs(t, nilBR.Push(ctx, []byte("x")), ErrClosed)
	_, err := nilBR.Pop(ctx, make([]byte, 8))
	require.ErrorIs(t, err, ErrClosed)
	_, err = nilBR.PopAlloc(ctx)
	require.ErrorIs(t, err, ErrClosed)
	_, err = nilBR.Reserve(ctx, 8)
	require.ErrorIs(t, err, ErrClosed)
	_, err = nilBR.Peek(ctx)
	require.ErrorIs(t, err, ErrClosed)

	// Shared-handle multi-goroutine MPSC & MPMC stress tests (verify atomic recoveryTracker under -race).
	for _, mode := range []RingMode{ModeMPSC, ModeMPMC} {
		t.Run("SharedHandle_"+mode.String(), func(t *testing.T) {
			finder := tempFinder(t)
			opts := []RingOption{WithName("shared-br"), WithFinder(finder), WithMode(mode), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 8, MaxWorkers: 16})}
			if mode == ModeMPMC {
				opts = append(opts, WithMaxMessageSize(128))
			}
			br, err := NewByteRing(1<<15, opts...)
			require.NoError(t, err)
			defer func() { require.NoError(t, br.Close()) }()

			// AttachByteRing with partial RecoveryConfig inherits MaxWorkers.
			att, err := AttachByteRing(WithName("shared-br"), WithFinder(finder), WithRecoveryConfig(RecoveryConfig{CheckThreshold: 16}))
			require.NoError(t, err)
			require.NoError(t, att.Close())

			const prods, perProd = 4, 500
			cons := 1
			if mode == ModeMPMC {
				cons = 4
			}
			expectedSum := uint64(prods * perProd * (perProd + 1) / 2)
			totalMsgs := int64(prods * perProd)
			var gotCount atomic.Int64
			var gotSum atomic.Uint64
			var pwg, cwg sync.WaitGroup

			for p := 0; p < prods; p++ {
				pwg.Add(1)
				go func() {
					defer pwg.Done()
					var buf [16]byte
					for i := uint64(1); i <= perProd; i++ {
						binary.LittleEndian.PutUint64(buf[:8], i)
						require.NoError(t, br.Push(ctx, buf[:8]))
					}
				}()
			}
			for c := 0; c < cons; c++ {
				cwg.Add(1)
				go func() {
					defer cwg.Done()
					var dst [128]byte
					for {
						msg, err := br.TryPop(dst[:])
						if err == ErrEmpty {
							if gotCount.Load() >= totalMsgs {
								return
							}
							time.Sleep(20 * time.Microsecond)
							continue
						}
						require.NoError(t, err)
						gotSum.Add(binary.LittleEndian.Uint64(msg[:8]))
						gotCount.Add(1)
					}
				}()
			}
			pwg.Wait()
			cwg.Wait()
			require.Equal(t, totalMsgs, gotCount.Load())
			require.Equal(t, expectedSum, gotSum.Load())
		})
	}
}

func TestByteRingZeroCopyHandlesAndConsumeBatch(t *testing.T) {
	// Zero-value and nil-pointer handle calls must be safe no-ops.
	var zeroWR WriteReservation
	var zeroRV ReadView
	require.False(t, zeroWR.Valid())
	require.Nil(t, zeroWR.Bytes())
	require.NoError(t, zeroWR.Commit())
	require.NoError(t, zeroWR.CommitLen(0))
	zeroWR.Cancel()
	require.False(t, zeroRV.Valid())
	require.Nil(t, zeroRV.Bytes())
	zeroRV.Release()

	var nilWR *WriteReservation
	var nilRV *ReadView
	require.False(t, nilWR.Valid())
	require.Nil(t, nilWR.Bytes())
	require.NoError(t, nilWR.Commit())
	require.NoError(t, nilWR.CommitLen(0))
	nilWR.Cancel()
	require.False(t, nilRV.Valid())
	require.Nil(t, nilRV.Bytes())
	nilRV.Release()

	cases := []struct {
		name string
		size uint64
		opts []RingOption
	}{
		{"SPSC", 256, []RingOption{WithMode(ModeSPSC)}},
		{"SPSCOverwrite", 1024, []RingOption{WithMode(ModeSPSC), WithOverwrite(true), WithMaxMessageSize(128)}},
		{"MPSC", 256, []RingOption{WithMode(ModeMPSC)}},
		{"MPMC", 1024, []RingOption{WithMode(ModeMPMC), WithMaxMessageSize(128)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			finder := tempFinder(t)
			opts := append([]RingOption{WithName("br-zc"), WithFinder(finder)}, tc.opts...)
			br, err := NewByteRing(tc.size, opts...)
			require.NoError(t, err)

			// Invalid CommitLen must return ErrInvalidSize and keep reservation valid.
			wr, err := br.TryReserve(16)
			require.NoError(t, err)
			require.True(t, wr.Valid())
			require.Equal(t, 16, len(wr.Bytes()))
			require.Equal(t, 16, cap(wr.Bytes()))
			require.ErrorIs(t, wr.CommitLen(-1), ErrInvalidSize)
			require.ErrorIs(t, wr.CommitLen(17), ErrInvalidSize)
			require.True(t, wr.Valid())
			copy(wr.Bytes(), []byte("hello-world"))
			require.NoError(t, wr.CommitLen(5))
			require.False(t, wr.Valid())
			require.Nil(t, wr.Bytes())
			require.NoError(t, wr.Commit())
			wr.Cancel()

			rv, err := br.TryPeek()
			require.NoError(t, err)
			require.True(t, rv.Valid())
			require.Equal(t, "hello", string(rv.Bytes()))
			require.Equal(t, len(rv.Bytes()), cap(rv.Bytes()))
			rv.Release()
			require.False(t, rv.Valid())
			require.Nil(t, rv.Bytes())
			rv.Release()

			// 0-byte TryReserve(0) + Commit + TryPeek across wrap-around boundary.
			for i := 0; i < 16; i++ {
				filler, err := br.TryReserve(48)
				require.NoError(t, err)
				require.Equal(t, 48, cap(filler.Bytes()))
				require.NoError(t, filler.Commit())
				view, err := br.TryPeek()
				require.NoError(t, err)
				require.Equal(t, 48, len(view.Bytes()))
				require.Equal(t, 48, cap(view.Bytes()))
				view.Release()

				zwr, err := br.TryReserve(0)
				require.NoError(t, err)
				require.True(t, zwr.Valid())
				require.NotNil(t, zwr.Bytes())
				require.Equal(t, 0, len(zwr.Bytes()))
				require.Equal(t, 0, cap(zwr.Bytes()))
				require.NoError(t, zwr.Commit())

				zrv, err := br.TryPeek()
				require.NoError(t, err)
				require.True(t, zrv.Valid())
				require.NotNil(t, zrv.Bytes())
				require.Equal(t, 0, len(zrv.Bytes()))
				require.Equal(t, 0, cap(zrv.Bytes()))
				zrv.Release()
			}

			// Post-Close handles return ErrClosed on Commit/CommitLen and report invalid.
			wr, err = br.TryReserve(8)
			require.NoError(t, err)
			require.NoError(t, br.Close())
			require.False(t, wr.Valid())
			require.Nil(t, wr.Bytes())
			require.ErrorIs(t, wr.Commit(), ErrClosed)
			wr.Cancel()

			br2, err := NewByteRing(tc.size, append([]RingOption{WithName("br-zc2"), WithFinder(finder)}, tc.opts...)...)
			require.NoError(t, err)
			wr2, err := br2.TryReserve(8)
			require.NoError(t, err)
			require.NoError(t, br2.Close())
			require.ErrorIs(t, wr2.CommitLen(4), ErrClosed)

			br3, err := NewByteRing(tc.size, append([]RingOption{WithName("br-zc3"), WithFinder(finder)}, tc.opts...)...)
			require.NoError(t, err)
			require.NoError(t, br3.TryPush([]byte("abc")))
			rv3, err := br3.TryPeek()
			require.NoError(t, err)
			require.NoError(t, br3.Close())
			require.False(t, rv3.Valid())
			require.Nil(t, rv3.Bytes())
			rv3.Release()
		})
	}

	t.Run("SPSCNormalConsumeBatch", func(t *testing.T) {
		finder := tempFinder(t)
		br, err := NewByteRing(256, WithName("br-cb"), WithFinder(finder), WithMode(ModeSPSC))
		require.NoError(t, err)
		defer func() { require.NoError(t, br.Close()) }()

		// Move tail close to wrap boundary, push messages spanning wrap + padding frame.
		for i := 0; i < 4; i++ {
			require.NoError(t, br.TryPush(bytes.Repeat([]byte{'x'}, 48)))
			_, err := br.TryPop(make([]byte, 64))
			require.NoError(t, err)
		}
		msgs := [][]byte{[]byte("one"), []byte("two"), bytes.Repeat([]byte{'w'}, 48), []byte("four")}
		n, err := br.TryPushBatch(msgs)
		require.NoError(t, err)
		require.Equal(t, 4, n)

		// Verify re-entrancy guard inside callback and early stop.
		var seen []string
		cn, err := br.TryConsumeBatch(4, func(msg []byte) bool {
			require.Equal(t, len(msg), cap(msg))
			_, popErr := br.TryPop(make([]byte, 64))
			require.ErrorIs(t, popErr, ErrAlreadyPinned)
			_, peekErr := br.TryPeek()
			require.ErrorIs(t, peekErr, ErrAlreadyPinned)
			_, cbErr := br.TryConsumeBatch(1, func(_ []byte) bool { return true })
			require.ErrorIs(t, cbErr, ErrAlreadyPinned)
			seen = append(seen, string(msg))
			return len(seen) < 2
		})
		require.NoError(t, err)
		require.Equal(t, 2, cn)
		require.Equal(t, []string{"one", "two"}, seen)

		// Drain remaining across wrap padding frame.
		seen = seen[:0]
		cn, err = br.TryConsumeBatch(10, func(msg []byte) bool {
			seen = append(seen, string(msg))
			return true
		})
		require.NoError(t, err)
		require.Equal(t, 2, cn)
		require.Equal(t, string(bytes.Repeat([]byte{'w'}, 48)), seen[0])
		require.Equal(t, "four", seen[1])
		require.Equal(t, uint64(0), br.Stats().Len)

		// Large total bytes (> cap/2) to exercise periodic Head flushing across multiple laps.
		payload := bytes.Repeat([]byte{'p'}, 24) // frameSize = 32B; cap/2 = 128B (flushes every 4 frames)
		var total int
		var done atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for i := 0; i < 64; i++ {
				require.NoError(t, br.Push(ctx, payload))
			}
			done.Store(true)
		}()
		for total < 64 {
			got, err := br.TryConsumeBatch(64, func(msg []byte) bool {
				require.Equal(t, payload, msg)
				require.Equal(t, len(msg), cap(msg))
				return true
			})
			require.NoError(t, err)
			total += got
			if got == 0 && !done.Load() {
				time.Sleep(50 * time.Microsecond)
			}
		}
		wg.Wait()
		require.Equal(t, 64, total)
	})
}

package shm

import (
	"path/filepath"
	"testing"
)

func benchFinder(b *testing.B) Finder {
	dir := b.TempDir()
	return func(name string) string {
		return filepath.Join(dir, name)
	}
}

func BenchmarkObjectReset(b *testing.B) {
	obj, err := New[testPOD](WithName("bench-obj"), WithFinder(benchFinder(b)))
	if err != nil {
		b.Fatal(err)
	}
	defer obj.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = obj.Reset()
	}
}

func BenchmarkRingSPSCNormalSingle(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-spsc"), WithFinder(benchFinder(b)))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.TryPush(uint64(i)); err != nil {
			b.Fatal(err)
		}
		if _, err := r.TryPop(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingSPSCNormalBatch(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-spsc-b"), WithFinder(benchFinder(b)))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	src := make([]uint64, 32)
	dst := make([]uint64, 32)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n, err := r.TryPushBatch(src)
		if err != nil || n != 32 {
			b.Fatalf("push batch: %d %v", n, err)
		}
		n, err = r.TryPopBatch(dst)
		if err != nil || n != 32 {
			b.Fatalf("pop batch: %d %v", n, err)
		}
	}
}

func BenchmarkRingSPSCOverwrite(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-spsc-ow"), WithFinder(benchFinder(b)), WithOverwrite(true))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.TryPush(uint64(i)); err != nil {
			b.Fatal(err)
		}
		if _, err := r.TryPop(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingMPMCSingle(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-mpmc"), WithFinder(benchFinder(b)), WithMode(ModeMPMC))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.TryPush(uint64(i)); err != nil {
			b.Fatal(err)
		}
		if _, err := r.TryPop(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingMPMCPadded(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-mpmc-pad"), WithFinder(benchFinder(b)), WithMode(ModeMPMC), WithPaddedSlots(true))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.TryPush(uint64(i)); err != nil {
			b.Fatal(err)
		}
		if _, err := r.TryPop(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingMPMCBatch(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-mpmc-b"), WithFinder(benchFinder(b)), WithMode(ModeMPMC))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	src := make([]uint64, 32)
	dst := make([]uint64, 32)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n, err := r.TryPushBatch(src)
		if err != nil || n != 32 {
			b.Fatalf("push batch: %d %v", n, err)
		}
		n, err = r.TryPopBatch(dst)
		if err != nil || n != 32 {
			b.Fatalf("pop batch: %d %v", n, err)
		}
	}
}

func BenchmarkByteRingSPSCPushPop(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-spsc"), WithFinder(benchFinder(b)), WithMode(ModeSPSC))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	msg := make([]byte, 64)
	dst := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := br.TryPush(msg); err != nil {
			b.Fatal(err)
		}
		if _, err := br.TryPop(dst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkByteRingMPSCPushPop(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-mpsc"), WithFinder(benchFinder(b)), WithMode(ModeMPSC))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	msg := make([]byte, 64)
	dst := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := br.TryPush(msg); err != nil {
			b.Fatal(err)
		}
		if _, err := br.TryPop(dst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkByteRingMPMCPushPop(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-mpmc"), WithFinder(benchFinder(b)), WithMode(ModeMPMC), WithMaxMessageSize(128))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	msg := make([]byte, 64)
	dst := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := br.TryPush(msg); err != nil {
			b.Fatal(err)
		}
		if _, err := br.TryPop(dst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingSPSCNormalZeroCopy(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-spsc-zc"), WithFinder(benchFinder(b)))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ws, err := r.TryReserve()
		if err != nil {
			b.Fatal(err)
		}
		*ws.Value() = uint64(i)
		ws.Commit()
		rs, err := r.TryPeek()
		if err != nil {
			b.Fatal(err)
		}
		_ = *rs.Value()
		rs.Release()
	}
}

func BenchmarkByteRingSPSCConsumeBatch(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-spsc-cb"), WithFinder(benchFinder(b)), WithMode(ModeSPSC))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	msg := make([]byte, 64)
	noop := func(_ []byte) bool { return true }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 16; j++ {
			if err := br.TryPush(msg); err != nil {
				b.Fatal(err)
			}
		}
		n, err := br.TryConsumeBatch(16, noop)
		if err != nil || n != 16 {
			b.Fatalf("consume batch: %d %v", n, err)
		}
	}
}

func BenchmarkByteRingSPSCZeroCopy(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-spsc-zc"), WithFinder(benchFinder(b)), WithMode(ModeSPSC))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wr, err := br.TryReserve(64)
		if err != nil {
			b.Fatal(err)
		}
		wr.Bytes()[0] = byte(i)
		if err := wr.Commit(); err != nil {
			b.Fatal(err)
		}
		rv, err := br.TryPeek()
		if err != nil {
			b.Fatal(err)
		}
		_ = rv.Bytes()[0]
		rv.Release()
	}
}

func BenchmarkRingMPMCZeroCopy(b *testing.B) {
	r, err := NewRing[uint64](1024, WithName("bench-mpmc-zc"), WithFinder(benchFinder(b)), WithMode(ModeMPMC))
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ws, err := r.TryReserve()
		if err != nil {
			b.Fatal(err)
		}
		*ws.Value() = uint64(i)
		ws.Commit()
		rs, err := r.TryPeek()
		if err != nil {
			b.Fatal(err)
		}
		_ = *rs.Value()
		rs.Release()
	}
}

func BenchmarkByteRingMPSCZeroCopy(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-mpsc-zc"), WithFinder(benchFinder(b)), WithMode(ModeMPSC))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wr, err := br.TryReserve(64)
		if err != nil {
			b.Fatal(err)
		}
		wr.Bytes()[0] = byte(i)
		if err := wr.Commit(); err != nil {
			b.Fatal(err)
		}
		rv, err := br.TryPeek()
		if err != nil {
			b.Fatal(err)
		}
		_ = rv.Bytes()[0]
		rv.Release()
	}
}

func BenchmarkByteRingMPMCZeroCopy(b *testing.B) {
	br, err := NewByteRing(1<<16, WithName("bench-br-mpmc-zc"), WithFinder(benchFinder(b)), WithMode(ModeMPMC), WithMaxMessageSize(128))
	if err != nil {
		b.Fatal(err)
	}
	defer br.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wr, err := br.TryReserve(64)
		if err != nil {
			b.Fatal(err)
		}
		wr.Bytes()[0] = byte(i)
		if err := wr.Commit(); err != nil {
			b.Fatal(err)
		}
		rv, err := br.TryPeek()
		if err != nil {
			b.Fatal(err)
		}
		_ = rv.Bytes()[0]
		rv.Release()
	}
}

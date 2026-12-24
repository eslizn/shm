package shm

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func dirFinder(dir string) Finder {
	return func(name string) string {
		return filepath.Join(dir, name)
	}
}

func startHelper(t *testing.T, mode, dir, name string, extra ...string) (*exec.Cmd, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperIPC$")
	env := append(os.Environ(),
		"SHM_TEST_HELPER="+mode,
		"SHM_TEST_DIR="+dir,
		"SHM_TEST_NAME="+name,
	)
	env = append(env, extra...)
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	return cmd, bufio.NewReader(stdout)
}

func waitReady(t *testing.T, r *bufio.Reader) {
	t.Helper()
	line, err := r.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "READY", strings.TrimSpace(line))
}

func TestHelperIPC(t *testing.T) {
	mode := os.Getenv("SHM_TEST_HELPER")
	if mode == "" {
		return
	}
	dir := os.Getenv("SHM_TEST_DIR")
	name := os.Getenv("SHM_TEST_NAME")
	finder := dirFinder(dir)
	ctx := context.Background()

	switch mode {
	case "object-write":
		obj, err := New[isoStructA](WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("object-write open: %v", err)
		}
		obj.Data().X = 987654
		obj.Data().Y = 42
		_ = obj.Close()

	case "concurrent-create":
		r, err := NewRing[uint64](64, WithName(name), WithFinder(finder), WithMode(ModeMPMC))
		if err != nil {
			t.Fatalf("concurrent-create open: %v", err)
		}
		id, _ := strconv.ParseUint(os.Getenv("SHM_TEST_ID"), 10, 64)
		for i := uint64(0); i < 5; i++ {
			if err := r.Push(ctx, id*1000+i); err != nil {
				t.Fatalf("concurrent-create push: %v", err)
			}
		}
		_ = r.Close()

	case "ring-spsc-produce":
		r, err := NewRing[uint64](32, WithName(name), WithFinder(finder), WithMode(ModeSPSC))
		if err != nil {
			t.Fatalf("ring-spsc-produce: %v", err)
		}
		for i := uint64(1); i <= 500; i++ {
			if err := r.Push(ctx, i); err != nil {
				t.Fatalf("push %d: %v", i, err)
			}
		}
		_ = r.Close()

	case "ring-mpmc-produce":
		r, err := AttachRing[uint64](WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("ring-mpmc-produce: %v", err)
		}
		base, _ := strconv.ParseUint(os.Getenv("SHM_TEST_BASE"), 10, 64)
		count, _ := strconv.ParseUint(os.Getenv("SHM_TEST_COUNT"), 10, 64)
		for i := uint64(0); i < count; i++ {
			if err := r.Push(ctx, base+i); err != nil {
				t.Fatalf("push: %v", err)
			}
		}
		_ = r.Close()

	case "bytering-produce":
		br, err := AttachByteRing(WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("bytering-produce: %v", err)
		}
		base, _ := strconv.ParseUint(os.Getenv("SHM_TEST_BASE"), 10, 64)
		count, _ := strconv.ParseUint(os.Getenv("SHM_TEST_COUNT"), 10, 64)
		var buf [64]byte
		for i := uint64(0); i < count; i++ {
			binary.LittleEndian.PutUint64(buf[:8], base+i)
			sz := 8 + int(i%41)
			if err := br.Push(ctx, buf[:sz]); err != nil {
				t.Fatalf("bytering push: %v", err)
			}
		}
		_ = br.Close()

	case "crash-ring-mpmc-prod":
		r, err := AttachRing[uint64](WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		if err := r.TryPush(1); err != nil {
			t.Fatalf("push 1: %v", err)
		}
		ws, err := r.TryReserve()
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		*ws.Value() = 999999
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed by parent before Commit.

	case "crash-ring-mpmc-cons":
		r, err := AttachRing[uint64](WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		_, err = r.TryPeek()
		if err != nil {
			t.Fatalf("peek: %v", err)
		}
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed by parent before Release.

	case "crash-ring-spsc-ow-cons":
		r, err := AttachRing[uint64](WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		_, err = r.TryPeek()
		if err != nil {
			t.Fatalf("peek: %v", err)
		}
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed by parent before Release.

	case "crash-bytering-mpsc-prod":
		br, err := AttachByteRing(WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		_, err = br.TryReserve(64)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed by parent while FrameWriting.

	case "crash-bytering-mpmc-prod":
		br, err := AttachByteRing(WithName(name), WithFinder(finder))
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		if err := br.TryPush([]byte("before-crash")); err != nil {
			t.Fatalf("push: %v", err)
		}
		_, err = br.TryReserve(64)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed by parent before Commit.

	case "crash-cold-restart-mpmc":
		r, err := NewRing[uint64](8, WithName(name), WithFinder(finder), WithMode(ModeMPMC))
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		for _, v := range []uint64{10, 20, 30} {
			if err := r.TryPush(v); err != nil {
				t.Fatalf("push %d: %v", v, err)
			}
		}
		_, err = r.TryReserve()
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed with 0 live peers remaining.

	case "crash-cold-restart-mpsc":
		br, err := NewByteRing(4096, WithName(name), WithFinder(finder), WithMode(ModeMPSC))
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		for _, msg := range []string{"a", "bb", "ccc"} {
			if err := br.TryPush([]byte(msg)); err != nil {
				t.Fatalf("push: %v", err)
			}
		}
		_, err = br.TryReserve(32)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		fmt.Println("READY")
		time.Sleep(30 * time.Second) // Killed with 0 live peers remaining.

	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func TestIPCObjectAndConcurrentCreate(t *testing.T) {
	dir := t.TempDir()
	finder := dirFinder(dir)

	obj, err := New[isoStructA](WithName("ipc-obj"), WithFinder(finder))
	require.NoError(t, err)
	defer func() { require.NoError(t, obj.Close()) }()

	cmd, _ := startHelper(t, "object-write", dir, "ipc-obj")
	require.NoError(t, cmd.Wait())
	require.Equal(t, int64(987654), obj.Data().X)
	require.Equal(t, uint32(42), obj.Data().Y)

	// 6 subprocesses concurrently create/open the same Ring[T].
	const nProcs = 6
	var wg sync.WaitGroup
	for i := 0; i < nProcs; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c, _ := startHelper(t, "concurrent-create", dir, "ipc-race", fmt.Sprintf("SHM_TEST_ID=%d", id+1))
			require.NoError(t, c.Wait())
		}(i)
	}
	wg.Wait()

	r, err := AttachRing[uint64](WithName("ipc-race"), WithFinder(finder))
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	seen := make(map[uint64]bool, nProcs*5)
	for i := 0; i < nProcs*5; i++ {
		v, err := r.TryPop()
		require.NoError(t, err)
		require.False(t, seen[v])
		seen[v] = true
	}
	require.Len(t, seen, nProcs*5)
}

func TestIPCRingAndByteRingTransfer(t *testing.T) {
	dir := t.TempDir()
	finder := dirFinder(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Ring[T] SPSC across processes.
	rSPSC, err := NewRing[uint64](32, WithName("ipc-spsc"), WithFinder(finder), WithMode(ModeSPSC))
	require.NoError(t, err)
	defer func() { require.NoError(t, rSPSC.Close()) }()
	prod, _ := startHelper(t, "ring-spsc-produce", dir, "ipc-spsc")
	for i := uint64(1); i <= 500; i++ {
		v, err := rSPSC.Pop(ctx)
		require.NoError(t, err)
		require.Equal(t, i, v)
	}
	require.NoError(t, prod.Wait())

	// Ring[T] MPMC across 2 child producers and parent consumer.
	rMPMC, err := NewRing[uint64](64, WithName("ipc-mpmc"), WithFinder(finder), WithMode(ModeMPMC))
	require.NoError(t, err)
	defer func() { require.NoError(t, rMPMC.Close()) }()
	p1, _ := startHelper(t, "ring-mpmc-produce", dir, "ipc-mpmc", "SHM_TEST_BASE=1", "SHM_TEST_COUNT=300")
	p2, _ := startHelper(t, "ring-mpmc-produce", dir, "ipc-mpmc", "SHM_TEST_BASE=1001", "SHM_TEST_COUNT=300")
	seen := make(map[uint64]bool, 600)
	for i := 0; i < 600; i++ {
		v, err := rMPMC.Pop(ctx)
		require.NoError(t, err)
		require.False(t, seen[v])
		seen[v] = true
	}
	require.NoError(t, p1.Wait())
	require.NoError(t, p2.Wait())

	// ByteRing MPSC across 2 child producers and parent consumer.
	brMPSC, err := NewByteRing(8192, WithName("ipc-br-mpsc"), WithFinder(finder), WithMode(ModeMPSC))
	require.NoError(t, err)
	defer func() { require.NoError(t, brMPSC.Close()) }()
	bp1, _ := startHelper(t, "bytering-produce", dir, "ipc-br-mpsc", "SHM_TEST_BASE=1", "SHM_TEST_COUNT=200")
	bp2, _ := startHelper(t, "bytering-produce", dir, "ipc-br-mpsc", "SHM_TEST_BASE=1001", "SHM_TEST_COUNT=200")
	dst := make([]byte, 128)
	bseen := make(map[uint64]bool, 400)
	for i := 0; i < 400; i++ {
		msg, err := brMPSC.Pop(ctx, dst)
		require.NoError(t, err)
		id := binary.LittleEndian.Uint64(msg[:8])
		require.False(t, bseen[id])
		bseen[id] = true
	}
	require.NoError(t, bp1.Wait())
	require.NoError(t, bp2.Wait())
}

func TestCrashRecoveryOnlineAndCold(t *testing.T) {
	dir := t.TempDir()
	finder := dirFinder(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("OnlineRingMPMCProducer", func(t *testing.T) {
		r, err := NewRing[uint64](8, WithName("cr-mpmc-p"), WithFinder(finder), WithMode(ModeMPMC))
		require.NoError(t, err)
		defer func() { require.NoError(t, r.Close()) }()

		cmd, stdout := startHelper(t, "crash-ring-mpmc-prod", dir, "cr-mpmc-p")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		require.NoError(t, r.TryPush(3))

		v1, err := r.Pop(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(1), v1)
		v3, err := r.Pop(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(3), v3)
		require.GreaterOrEqual(t, r.Stats().Recovered, uint64(1))
	})

	t.Run("OnlineRingMPMCConsumer", func(t *testing.T) {
		r, err := NewRing[uint64](4, WithName("cr-mpmc-c"), WithFinder(finder), WithMode(ModeMPMC))
		require.NoError(t, err)
		defer func() { require.NoError(t, r.Close()) }()

		for i := uint64(1); i <= 4; i++ {
			require.NoError(t, r.TryPush(i))
		}
		cmd, stdout := startHelper(t, "crash-ring-mpmc-cons", dir, "cr-mpmc-c")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		// Should recover dead consumer's slot automatically when queue wraps.
		require.NoError(t, r.Push(ctx, 5))
		require.GreaterOrEqual(t, r.Stats().Recovered, uint64(1))
	})

	t.Run("OnlineRingSPSCOverwrite", func(t *testing.T) {
		r, err := NewRing[uint64](4, WithName("cr-spsc-ow"), WithFinder(finder), WithMode(ModeSPSC), WithOverwrite(true))
		require.NoError(t, err)
		defer func() { require.NoError(t, r.Close()) }()

		for i := uint64(1); i <= 4; i++ {
			require.NoError(t, r.TryPush(i))
		}
		cmd, stdout := startHelper(t, "crash-ring-spsc-ow-cons", dir, "cr-spsc-ow")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		require.NoError(t, r.Push(ctx, 5))
		require.GreaterOrEqual(t, r.Stats().Recovered, uint64(1))
	})

	t.Run("OnlineByteRingMPSC", func(t *testing.T) {
		br, err := NewByteRing(4096, WithName("cr-br-mpsc"), WithFinder(finder), WithMode(ModeMPSC))
		require.NoError(t, err)
		defer func() { require.NoError(t, br.Close()) }()

		cmd, stdout := startHelper(t, "crash-bytering-mpsc-prod", dir, "cr-br-mpsc")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		require.NoError(t, br.TryPush([]byte("healthy-after-kill")))
		msg, err := br.Pop(ctx, make([]byte, 128))
		require.NoError(t, err)
		require.Equal(t, "healthy-after-kill", string(msg))
		require.GreaterOrEqual(t, br.Stats().Recovered, uint64(1))
	})

	t.Run("OnlineByteRingMPMC", func(t *testing.T) {
		br, err := NewByteRing(8192, WithName("cr-br-mpmc"), WithFinder(finder), WithMode(ModeMPMC), WithMaxMessageSize(1024))
		require.NoError(t, err)
		defer func() { require.NoError(t, br.Close()) }()

		cmd, stdout := startHelper(t, "crash-bytering-mpmc-prod", dir, "cr-br-mpmc")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		require.NoError(t, br.TryPush([]byte("after-crash")))
		m1, err := br.PopAlloc(ctx)
		require.NoError(t, err)
		require.Equal(t, "before-crash", string(m1))
		m2, err := br.PopAlloc(ctx)
		require.NoError(t, err)
		require.Equal(t, "after-crash", string(m2))
		require.GreaterOrEqual(t, br.Stats().Recovered, uint64(1))
	})

	t.Run("ColdRestartRingMPMC", func(t *testing.T) {
		cmd, stdout := startHelper(t, "crash-cold-restart-mpmc", dir, "cr-cold-mpmc")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		// 0 live peers remain: attaching triggers immediate cold-restart repair and preserves [10,20,30].
		r, err := AttachRing[uint64](WithName("cr-cold-mpmc"), WithFinder(finder))
		require.NoError(t, err)
		defer func() { require.NoError(t, r.Close()) }()

		require.GreaterOrEqual(t, r.Stats().Recovered, uint64(1))
		require.NoError(t, r.TryPush(40))

		var got []uint64
		for i := 0; i < 4; i++ {
			v, err := r.Pop(ctx)
			require.NoError(t, err)
			got = append(got, v)
		}
		require.Equal(t, []uint64{10, 20, 30, 40}, got)
	})

	t.Run("ColdRestartByteRingMPSC", func(t *testing.T) {
		cmd, stdout := startHelper(t, "crash-cold-restart-mpsc", dir, "cr-cold-mpsc")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		br, err := AttachByteRing(WithName("cr-cold-mpsc"), WithFinder(finder))
		require.NoError(t, err)
		defer func() { require.NoError(t, br.Close()) }()

		require.GreaterOrEqual(t, br.Stats().Recovered, uint64(1))
		require.NoError(t, br.TryPush([]byte("dddd")))

		var got []string
		for i := 0; i < 4; i++ {
			msg, err := br.PopAlloc(ctx)
			require.NoError(t, err)
			got = append(got, string(msg))
		}
		require.Equal(t, []string{"a", "bb", "ccc", "dddd"}, got)
	})

	t.Run("OnlineRingSPSCOverwriteConsumerToConsumer", func(t *testing.T) {
		r, err := NewRing[uint64](4, WithName("cr-spsc-ow-c2c"), WithFinder(finder), WithMode(ModeSPSC), WithOverwrite(true))
		require.NoError(t, err)
		require.NoError(t, r.TryPush(11))
		require.NoError(t, r.TryPush(22))

		cmd, stdout := startHelper(t, "crash-ring-spsc-ow-cons", dir, "cr-spsc-ow-c2c")
		waitReady(t, stdout)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()

		// Queue is NOT full (2 of 4); a new consumer attaching while producer stays live
		// must automatically recover the dead consumer's Reading slot. The pinned message was
		// never released, so it is redelivered (at-least-once): 11 then 22.
		c2, err := AttachRing[uint64](WithName("cr-spsc-ow-c2c"), WithFinder(finder))
		require.NoError(t, err)
		defer func() { require.NoError(t, c2.Close()) }()
		defer func() { require.NoError(t, r.Close()) }()

		v, err := c2.Pop(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(11), v)
		v, err = c2.Pop(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(22), v)
		require.GreaterOrEqual(t, c2.Stats().Recovered, uint64(1))
	})
}

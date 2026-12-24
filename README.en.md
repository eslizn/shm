# Go Shared Memory (`shm`)

[![CI](https://github.com/eslizn/shm/actions/workflows/ci.yml/badge.svg)](https://github.com/eslizn/shm/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/eslizn/shm.svg)](https://pkg.go.dev/github.com/eslizn/shm)

[简体中文](README.md) | English

A cross-platform Go 1.23+ shared memory library providing safe handle-based mappings, typed POD objects, high-performance lock-free ring queues, and **cross-container / cross-process crash auto-recovery** with zero background heartbeat goroutines. No third-party runtime dependencies beyond `golang.org/x/sys`.

## Features

- **Cross-platform parity**: Full support for **Linux, macOS, Windows, and FreeBSD**. Passes `go vet` and `go build` cleanly across `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`, and `freebsd/amd64`.
- **Safe handle-based API (`Region` & `Object[T]`)**:
  - Idempotent `Close()` backed by `atomic.Bool`, always unmapping memory and releasing locks/fds even if `Flush()` fails;
  - Zero-allocation in-place `Reset()` using `clear`, eliminating whole-object heap copies;
  - `Sizeof[T]()` returns `reflect.TypeFor[T]().Size()`, matching compiler layout exactly (including trailing zero-sized field padding);
  - Structural `TypeHash[T]()` allows separately compiled binaries declaring isomorphic structs to share rings safely while rejecting mismatched layouts of the same byte size.
- **High-performance lock-free ring queues**:
  - **`Ring[T]`**: Fixed-capacity typed generic queue supporting `ModeSPSC` (wait-free with local cursor caching), `ModeSPSC` + `WithOverwrite(true)` (62-bit monotonic state machine, zero tearing, `-race` clean), and `ModeMPMC` (2x-stepped Vyukov queue with safe `Cancel()` and single-CAS batching).
  - **`ByteRing`**: Byte-message queue with unified `bufferBytes` semantics—switch `ModeSPSC` (8B-aligned variable frames), `ModeSPSC` + `WithOverwrite(true)` (ABA-free fixed-slot state machine), `ModeMPSC` (Aeron-style 16B-aligned variable frames with `CommitLen` and `FrameSkipped`), or `ModeMPMC` (runtime fixed-slot 2x Vyukov) with a single `WithMode` option.
- **Crash auto-recovery across processes and containers**:
  - Backed by **kernel byte-range liveness locks** placed beyond EOF (`1<<50`): zero background heartbeat goroutines, zero hot-path overhead, and zero GC / CPU-throttle false positives;
  - On `SIGKILL` / OOM / `TerminateProcess`, the OS kernel releases locks immediately—supporting both **cold-restart repair** (Byte `1` sentinel proves 0 live peers and preserves 100% of committed unread items) and **online lock-free recovery**.
- **Hot attach & auto-discovery**: `AttachRing[T]` / `AttachByteRing` parse the 128B CL0 header via `encoding/binary` (with CRC32 verification) to discover capacity, mode, flags, and `MaxWorkers` automatically.

## Installation

Requires **Go 1.23+**.

```bash
go get github.com/eslizn/shm
```

## Quick Start

### 1. Shared POD Object (`Object[T]`)

```go
package main

import (
	"fmt"

	"github.com/eslizn/shm"
)

type Config struct {
	Version int
	Enabled bool
}

func main() {
	obj, err := shm.New[Config](shm.WithName("app-config"))
	if err != nil {
		panic(err)
	}
	defer obj.Close()

	obj.Data().Version = 2
	obj.Data().Enabled = true
	fmt.Println("Config:", *obj.Data())

	// Optional: synchronous flush and zero-alloc reset
	if err := obj.Flush(); err != nil {
		panic(err)
	}
	if err := obj.Reset(); err != nil {
		panic(err)
	}
}
```

### 2. Typed Lock-Free Ring Queue (`Ring[T]`)

```go
package main

import (
	"context"
	"fmt"

	"github.com/eslizn/shm"
)

func main() {
	q, err := shm.NewRing[uint64](1024,
		shm.WithName("events"),
		shm.WithMode(shm.ModeMPMC),
		shm.WithPaddedSlots(true),
	)
	if err != nil {
		panic(err)
	}
	defer q.Close()

	ctx := context.Background()
	if err := q.Push(ctx, 42); err != nil {
		panic(err)
	}

	// Another process can attach and auto-discover capacity, mode, and flags:
	consumer, err := shm.AttachRing[uint64](shm.WithName("events"))
	if err != nil {
		panic(err)
	}
	defer consumer.Close()

	v, err := consumer.Pop(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Println("Received:", v)
}
```

### 3. Byte Message Queue (`ByteRing`)

```go
package main

import (
	"fmt"

	"github.com/eslizn/shm"
)

func main() {
	br, err := shm.NewByteRing(1<<20,
		shm.WithName("messages"),
		shm.WithMode(shm.ModeMPSC), // switch ModeSPSC / ModeMPSC / ModeMPMC with one option
	)
	if err != nil {
		panic(err)
	}
	defer br.Close()

	// Zero-copy reserve + CommitLen (publish only the written byte count)
	wr, err := br.TryReserve(128)
	if err != nil {
		panic(err)
	}
	n := copy(wr.Bytes(), "hello shm")
	if err := wr.CommitLen(n); err != nil {
		panic(err)
	}

	// Zero-allocation batch consumption directly from shared memory
	_, err = br.TryConsumeBatch(32, func(msg []byte) bool {
		fmt.Println("Consumed:", string(msg))
		return true // return false to stop early after releasing current message
	})
	if err != nil {
		panic(err)
	}
}
```

### 4. Cross-Process Attach & Crash Auto-Recovery

```go
package main

import (
	"context"
	"fmt"

	"github.com/eslizn/shm"
)

func main() {
	q, err := shm.NewRing[uint64](64,
		shm.WithName("ipc-jobs"),
		shm.WithMode(shm.ModeMPMC),
		shm.WithAutoRecover(true), // enabled by default
		shm.WithRecoveryConfig(shm.RecoveryConfig{
			CheckThreshold: 64,
			MaxWorkers:     128,
		}),
	)
	if err != nil {
		panic(err)
	}
	defer q.Close()

	// If a peer is SIGKILLed while holding Reserve/Peek:
	// - Live peers probe kernel locks after CheckThreshold stalls and recover lock-free;
	// - Call q.Recover() explicitly to scan and repair immediately;
	// - After all peers exit, the next attach acquires Byte 1 exclusively for 0ms cold repair
	//   while preserving all committed unread entries.
	repaired, err := q.Recover()
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	_ = q.Push(ctx, 100)
	fmt.Printf("repaired=%d stats=%+v\n", repaired, q.Stats())
}
```

## Ring Mode Guide

| Queue & Mode | Internal Layout | Concurrency | Overwrite | `MaxMessageSize()` | `Stats().Len` / `Cap` Unit |
|---|---|---|---|---|---|
| `Ring[T]` + `ModeSPSC` (default) | Contiguous `[cap]T` | Wait-Free, 1P1C | No | `unsafe.Sizeof(T)` | **Items / slots** |
| `Ring[T]` + `ModeSPSC` + `WithOverwrite(true)` | 62-bit monotonic `seq` + `owner` | Lock-Free, 1P1C | Yes | `unsafe.Sizeof(T)` | **Items / slots** |
| `Ring[T]` + `ModeMPMC` | 2x-stepped Vyukov slots | Lock-Free, MPMC | No | `unsafe.Sizeof(T)` | **Items / slots** |
| `ByteRing` + `ModeSPSC` (default) | 8B-aligned variable frames | Wait-Free, 1P1C | No | `cap/2 - 8` | **Bytes** |
| `ByteRing` + `ModeSPSC` + `WithOverwrite(true)` | Fixed-slot 62-bit state machine | Lock-Free, 1P1C | Yes | `WithMaxMessageSize` (default 4096) | **Slots** |
| `ByteRing` + `ModeMPSC` | Aeron-style 16B-aligned variable frames | Lock-Free, MPSC | No | `cap/2 - 16` (capped at `256MB-16`) | **Bytes** |
| `ByteRing` + `ModeMPMC` | Fixed-slot 2x Vyukov | Lock-Free, MPMC | No | `WithMaxMessageSize` (default 4096) | **Slots** |

> **Role exclusivity**: with `WithAutoRecover` (default), the producer/consumer roles of `ModeSPSC` and the consumer role of `ModeMPSC` are exclusive across all attached handles. A handle claims a role on its first operation in that direction; other live handles then get `ErrRoleTaken` for the same direction. The role is released on `Close()` or taken over after the holder crashes. Within one handle the single-producer/single-consumer contract is still the caller's job (do not write or read concurrently from multiple goroutines on the same handle). With `WithAutoRecover(false)` roles cannot be arbitrated and are entirely the caller's responsibility.

## API Reference

### Regions, Objects & POD Helpers

- `OpenRegion(size int64, opts ...Option) (*Region, error)`: `Bytes()`, `Size()`, `Path()`, `Created()`, `Reset()`, `Flush()`, `Close()`, `Unlink()`
- `Remove(name string, opts ...Option) error`: unlinks the backing shared memory file
- `New[T any](opts ...Option) (*Object[T], error)`: `Data()`, `Reset()`, `Flush()`, `Close()`, `Unlink()`, `Created()`, `Size()`, `Path()`, `Region()`
- `ValidateType[T any]() error` / `Sizeof[T any]() (int, error)` / `TypeHash[T any]() uint64`

### Lock-Free Ring Queues

- **`Ring[T]`**: `NewRing[T](capacity, opts...)`, `AttachRing[T](opts...)`, `TryPush`, `TryPop`, `Push(ctx, v)`, `Pop(ctx)`, `TryPushBatch`, `TryPopBatch`, `TryReserve`, `Reserve(ctx)`, `TryPeek`, `Peek(ctx)`, `Recover()`, `Stats()`, `ActiveWorkers()`, `Reset()`, `Flush()`, `Close()`, `Unlink()`
  - Zero-copy value handles: `WriteSlot[T]` (`Valid()`, `Value()`, `Commit() error`, `Cancel()`), `ReadSlot[T]` (`Valid()`, `Value()`, `Release()`) — 24B zero-alloc value handles; do not copy after creation (pass pointer across helpers)
- **`ByteRing`**: `NewByteRing(bufferBytes, opts...)`, `AttachByteRing(opts...)`, `MaxMessageSize()`, `TryPush`, `Push(ctx, msg)`, `TryPushBatch`, `TryPop(dst)`, `Pop(ctx, dst)`, `TryPopAlloc()`, `PopAlloc(ctx)`, `TryPopBatch(maxCount)`, `TryConsumeBatch(maxCount, fn)`, `TryReserve(size)`, `Reserve(ctx, size)`, `TryPeek()`, `Peek(ctx)`, `Recover()`, `Stats()`, `ActiveWorkers()`, `Reset()`, `Flush()`, `Close()`, `Unlink()`
  - Zero-copy value handles: `WriteReservation` (`Valid()`, `Bytes()`, `Commit()`, `CommitLen(n)`, `Cancel()`), `ReadView` (`Valid()`, `Bytes()`, `Release()`) — 40B zero-alloc value handles (3-index slices with `cap == len`); do not copy after creation (pass pointer across helpers)
- **Lifecycle semantics**:
  - `Stats()` performs no syscalls and is safe on `nil` / closed handles (returns static fields only); the live handle count is now exposed via `ActiveWorkers()` (probes kernel locks).
  - `Reset()` discards all unconsumed data and zeroes counters and the data area but **keeps cursors monotonic** (Head advances to Tail), so peers' cached cursors stay valid. It must not race with in-flight reads/writes; it returns `ErrAlreadyReserved` / `ErrAlreadyPinned` if this handle holds an uncommitted reservation or unreleased view.
  - `Close()` may run concurrently with in-flight operations on other goroutines: unmapping is deferred until the last in-flight operation returns, and later operations return `ErrClosed`.

### Options

| Option | Scope | Default | Description |
|---|---|---|---|
| `WithName(name)` | Common | `typ.Name()` for named `T` | Logical shared memory name (required for anonymous types, `Region`, `ByteRing`) |
| `WithFinder(fn)` | Common | Platform default (directory overridable via `SHM_DIR`) | Custom path resolver (`nil` returns `ErrInvalidOption`); names must be local relative paths without `..` |
| `WithForce(bool)` | Common | `false` | Rebuild & zero on size/header/layout mismatch or corruption (preserves matching data); refuses with `ErrBusy` while other live handles are attached |
| `WithPerm(mode)` | Common | `0600` | Unix file mode; explicit value applies `fchmod` on creation to bypass `umask` |
| `WithSyncOnClose(bool)` | Common | `false` | Whether `Close()` calls `Flush()` |
| `WithPreallocate(bool)` | Common | Linux `true` | Preallocate backing pages via `fallocate` on Linux (graceful fallback if unsupported) |
| `WithCreateOnly(bool)` | Common | `false` | Fail with `ErrAlreadyExists` if target exists |
| `WithOpenOnly(bool)` | Common | `false` | Fail with `ErrNotFound` if target does not exist |
| `WithReadOnly(bool)` | Region/Object only | `false` | Read-only mapping (`Reset`/`Flush` return `ErrReadOnly`) |
| `WithMode(mode)` | Ring only | `ModeSPSC` | Concurrency mode: `ModeSPSC`, `ModeMPSC` (`ByteRing` only), `ModeMPMC` |
| `WithOverwrite(bool)` | Ring only | `false` | Evict oldest entry when full (`ModeSPSC` only) |
| `WithMaxMessageSize(n)` | Ring only | `4096` fixed / auto var | Maximum payload size in bytes for `ByteRing` |
| `WithSlotCount(n)` | Ring only | Auto-derived | Explicit power-of-2 slot count (≥ 2) for fixed-slot `ByteRing` modes |
| `WithPaddedSlots(bool)` | Ring only | `false` | Align slots to 128B cache lines to reduce false sharing |
| `WithBackoff(cfg)` | Ring only | `32/16/50µs/1ms` | Three-stage backoff (spin → `Gosched` → exponential timer + `ctx`); `0` fields use defaults, negative `SpinCount`/`YieldCount` skip that stage |
| `WithAutoRecover(bool)` | Ring only | `true` | Enable kernel byte-range lock crash auto-recovery |
| `WithRecoveryConfig(cfg)` | Ring only | `64 / 128` | `CheckThreshold`, `MaxWorkers` (`0` inherits header on `Attach*`); `StallTimeout` is deprecated and ignored (liveness relies solely on kernel locks, no timeout-based guessing) |

### Sentinel Errors (20)

| Error | Description |
|---|---|
| `ErrInvalidType` | `T` contains pointers/references or is zero-sized |
| `ErrInvalidSize` | Size ≤ 0, non-power-of-2/tiny capacity, 32-bit overflow, file size mismatch (`!force`), negative reserve size, or out-of-range `CommitLen` (preserves reservation) |
| `ErrInvalidOption` | Invalid or conflicting options: bad name (absolute path, `..` escape, NUL, ...), `nil` finder, `CreateOnly`+`OpenOnly`, `ReadOnly`+`Force`, invalid mode/overwrite combination, `MaxWorkers` out of range, anonymous type without `WithName` |
| `ErrBusy` | `WithForce(true)` needs a rebuild but other live handles still have the file attached |
| `ErrRoleTaken` | SPSC producer/consumer role or MPSC consumer role is held by another live handle |
| `ErrSystemCall` | Wrapped OS syscall failure |
| `ErrClosed` | Operation attempted on a closed (or nil) handle |
| `ErrReadOnly` | Write, `Reset`, or `Flush` attempted on a read-only mapping |
| `ErrAlreadyExists` | Target exists with `WithCreateOnly(true)` |
| `ErrNotFound` | Target missing with `WithOpenOnly(true)` or `Attach*` |
| `ErrCorrupted` | Header magic, version, endian, `State`, offset, or CRC32 check failed; or an invalid frame header / stored length above `MaxMessageSize()` was read from the queue |
| `ErrLayoutMismatch` | Ring mode, flags, `MaxWorkers`, capacity, slot layout, or `TypeHash` mismatch |
| `ErrFull` / `ErrEmpty` | Non-blocking write on full / read on empty queue |
| `ErrSlotPinned` | Oldest slot in SPSC Overwrite mode is pinned by a live consumer's `Peek` |
| `ErrMessageTooLarge` | `ByteRing` write or reserve exceeds `MaxMessageSize()` |
| `ErrBufferTooSmall` | `ByteRing.TryPop(dst)` buffer too small (message is never consumed, in all modes) |
| `ErrAlreadyReserved` / `ErrAlreadyPinned` | SPSC handle already holds an uncommitted reservation or unreleased view |
| `ErrTooManyWorkers` | All `MaxWorkers` kernel liveness lock slots are occupied by live handles |

## Platform Support Matrix

| Dimension | Linux | macOS | Windows | FreeBSD |
|---|---|---|---|---|
| Default path (`SHM_DIR` first) | `/dev/shm` (fallback `os.TempDir()`) | `os.TempDir()` | `os.TempDir()` | `os.TempDir()` |
| Preallocation | `fallocate` (graceful fallback) | `ftruncate` | `SetFilePointer` + `SetEndOfFile` (64-bit) | `ftruncate` |
| Byte-range liveness locks | `F_OFD_SETLK` / `F_OFD_GETLK` (fallback `F_SETLK`) | `inodeLockTable` + POSIX `F_SETLK` / `F_GETLK` | `LockFileEx` / `UnlockFileEx` | `inodeLockTable` + POSIX `F_SETLK` |
| Explicit `Flush()` | `msync(MS_SYNC)` | `msync(MS_SYNC)` | `FlushViewOfFile` + `FlushFileBuffers` | `msync(MS_SYNC)` |
| File mode & handles | `O_CLOEXEC` + `0600` + `fchmod` | `O_CLOEXEC` + `0600` + `fchmod` | `UTF16PtrFromString` + `FILE_SHARE_DELETE` | `O_CLOEXEC` + `0600` + `fchmod` |
| Cache-line alignment | 128B | 128B (matches Apple Silicon) | 128B | 128B |

## Benchmarks

Measured on `linux/amd64` (`Intel(R) Xeon(R) CPU @ 2.00GHz, 4 vCPU`) with `go test -bench=. -benchmem -benchtime=200ms -run=^$ ./...`:

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkObjectReset` | 33.21 | 0 | 0 |
| `BenchmarkRingSPSCNormalSingle` | 66.84 | 0 | 0 |
| `BenchmarkRingSPSCNormalBatch` (32 items) | 108.5 | 0 | 0 |
| `BenchmarkRingSPSCOverwrite` | 133.8 | 0 | 0 |
| `BenchmarkRingMPMCSingle` | 120.4 | 0 | 0 |
| `BenchmarkRingMPMCPadded` | 119.8 | 0 | 0 |
| `BenchmarkRingMPMCBatch` (32 items) | 1640 | 0 | 0 |
| `BenchmarkByteRingSPSCPushPop` (64B) | 96.20 | 0 | 0 |
| `BenchmarkByteRingSPSCConsumeBatch` (16×64B) | 1017 | 0 | 0 |
| `BenchmarkByteRingMPSCPushPop` (64B) | 194.7 | 0 | 0 |
| `BenchmarkByteRingMPMCPushPop` (64B) | 151.5 | 0 | 0 |
| `BenchmarkRingSPSCNormalZeroCopy` (`Reserve`+`Peek`) | 120.5 | 0 | 0 |
| `BenchmarkRingMPMCZeroCopy` (`Reserve`+`Peek`) | 179.5 | 0 | 0 |
| `BenchmarkByteRingSPSCZeroCopy` (`Reserve`+`Peek`) | 206.1 | 0 | 0 |
| `BenchmarkByteRingMPSCZeroCopy` (`Reserve`+`Peek`) | 292.5 | 0 | 0 |
| `BenchmarkByteRingMPMCZeroCopy` (`Reserve`+`Peek`) | 250.6 | 0 | 0 |

> Note: Every hot path—single-item, batch, `TryConsumeBatch`, `Object.Reset`, and zero-copy `TryReserve`/`TryPeek` handles across all modes—performs **0 B/op, 0 allocs/op**.

## Operational Notes

1. **`Close()` vs `Unlink()`**: `Close()` only unmaps the current handle and releases its liveness lock; backing data remains available for live peers and hot restarts. Only call `Unlink()` / `Remove()` after all participating processes have exited to prevent inode split-brain (and on Windows, recreating the same name requires all handles to close first).
2. **`WithForce(true)` only applies without live peers**: when a rebuild is needed (size/layout mismatch or corruption) it first verifies no other live handle is attached, otherwise it returns `ErrBusy`, avoiding `SIGBUS` on peers or silently wiped data.
3. **Docker / Kubernetes `/dev/shm` sizing**: Container defaults are often 64MB. Linux enables `WithPreallocate(true)` (`fallocate`) by default so out-of-space fails immediately with `ENOSPC` instead of causing delayed `SIGBUS`.
4. **Cross-container sharing**: Share the IPC namespace (`--ipc=container:...`) or mount a shared `emptyDir(medium: Memory)` volume via `WithFinder`.
5. **Cross-user sharing**: Unix defaults to `0600`. Pass `WithPerm(0660)` explicitly to apply `fchmod` bypassing `umask`.
6. **Cross-language / mixed 32–64 bit**: Prefer `ByteRing` (fixed-width header with endianness magic check).
7. **File format version**: `Object[T]` files now carry a 64B header (magic, version, `TypeHash`, size) and the queue header is v2 (new role and MPSC journal fields); files created by older versions must be rebuilt with `WithForce(true)`.

## Development

```bash
make test   # unit tests, -race stress tests, multi-process IPC, and SIGKILL crash recovery tests
make vet    # go vet & go build across linux/darwin(amd64+arm64)/windows(amd64+arm64)/freebsd
make bench  # throughput and allocation benchmarks
```

For detailed design rationale, binary layout, concurrency proofs, and recovery protocols, see [`docs/design.md`](docs/design.md).

## License

MIT

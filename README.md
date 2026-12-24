# Go Shared Memory (`shm`)

[![CI](https://github.com/eslizn/shm/actions/workflows/ci.yml/badge.svg)](https://github.com/eslizn/shm/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/eslizn/shm.svg)](https://pkg.go.dev/github.com/eslizn/shm)

简体中文 | [English](README.en.md)

面向 Go 1.23+ 的跨平台共享内存库，提供安全的句柄式内存映射、类型化 POD 共享对象、高性能无锁环形队列，以及零后台心跳协程的**跨容器/跨进程崩溃自动恢复**能力。除 `golang.org/x/sys` 外无其他第三方运行时依赖。

## 核心特性

- **跨平台行为一致**：完整适配 **Linux、macOS、Windows、FreeBSD**，七大架构目标（`linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64`、`windows/amd64`、`windows/arm64`、`freebsd/amd64`）`go vet` 与 `go build` 零错误零警告。
- **安全的句柄式 API（`Region` & `Object[T]`）**：
  - `Close()` 基于 `atomic.Bool` 幂等关闭，即使 `Flush()` 失败也确保解除映射并释放锁与文件描述符；
  - `Reset()` 原地零分配清零（`clear`），避免大对象在 Go 堆上整块拷贝；
  - `Sizeof[T]()` 直接返回 `reflect.TypeFor[T]().Size()`，完全对齐编译器内存布局（含尾部零尺寸字段填充）；
  - 跨进程结构布局哈希 `TypeHash[T]()`，允许独立编译的二进制进程共享同构结构体，同时拦截同尺寸异字段错挂。
- **高性能无锁环形队列**：
  - **`Ring[T]`**：定长泛型 POD 队列，支持 `ModeSPSC`（Wait-Free + 本地游标缓存）、`ModeSPSC` + `WithOverwrite(true)`（62 位单调状态机，无撕裂读且 `-race` 洁净）与 `ModeMPMC`（2x 步进 Vyukov 队列，支持安全 `Cancel()` 与单 CAS 批量预留）。
  - **`ByteRing`**：统一 `bufferBytes` 入参语义的字节消息队列，仅切换 `WithMode` 即可在 `ModeSPSC`（8B 对齐变长帧）、`ModeSPSC` + `WithOverwrite(true)`（固定槽位 ABA 免疫）、`ModeMPSC`（Aeron 风格 16B 对齐变长帧，支持 `CommitLen` 与 `FrameSkipped`）和 `ModeMPMC`（运行时定长槽位 2x Vyukov）之间无缝切换。
- **跨容器 / 跨进程崩溃自动恢复**：
  - 基于**内核字节范围活体锁**（锁偏移置于 EOF 之外 `1<<50`），零后台心跳协程、零热路径额外开销、零 GC/CPU 节流误判；
  - 进程因 `SIGKILL` / OOM / `TerminateProcess` 崩溃时，OS 内核瞬间释放锁；同时支持**冷重启修复**（Byte `1` 全局哨兵锁证明 0 存活对端，100% 保留已提交未消费数据）与**在线无锁热恢复**。
- **热接管与自动发现**：`AttachRing[T]` / `AttachByteRing` 通过纯 `encoding/binary` 解析 128B CL0 元数据与 CRC32 校验，自动发现容量、模式、标志与 `MaxWorkers`。

## 安装

要求 **Go 1.23+**。

```bash
go get github.com/eslizn/shm
```

## 快速上手

### 1. 共享 POD 对象（`Object[T]`）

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

	// 可选：同步刷盘与零分配清零
	if err := obj.Flush(); err != nil {
		panic(err)
	}
	if err := obj.Reset(); err != nil {
		panic(err)
	}
}
```

### 2. 定长泛型无锁队列（`Ring[T]`）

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

	// 另一进程可直接 AttachRing 自动发现容量、模式与选项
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

### 3. 字节消息队列（`ByteRing`）

```go
package main

import (
	"fmt"

	"github.com/eslizn/shm"
)

func main() {
	br, err := shm.NewByteRing(1<<20,
		shm.WithName("messages"),
		shm.WithMode(shm.ModeMPSC), // 仅改此选项即可切换 ModeSPSC / ModeMPSC / ModeMPMC
	)
	if err != nil {
		panic(err)
	}
	defer br.Close()

	// 零拷贝预留 + CommitLen（按实际写入长度提交）
	wr, err := br.TryReserve(128)
	if err != nil {
		panic(err)
	}
	n := copy(wr.Bytes(), "hello shm")
	if err := wr.CommitLen(n); err != nil {
		panic(err)
	}

	// 零堆分配批量消费
	_, err = br.TryConsumeBatch(32, func(msg []byte) bool {
		fmt.Println("Consumed:", string(msg))
		return true // 返回 false 可在释放当前消息后提前终止
	})
	if err != nil {
		panic(err)
	}
}
```

### 4. 跨进程挂载与崩溃自动恢复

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
		shm.WithAutoRecover(true), // 默认已开启
		shm.WithRecoveryConfig(shm.RecoveryConfig{
			CheckThreshold: 64,
			MaxWorkers:     128,
		}),
	)
	if err != nil {
		panic(err)
	}
	defer q.Close()

	// 某生产/消费进程在 Reserve/Peek 中途被 SIGKILL 后：
	// - 存活对端连续卡滞达到 CheckThreshold 会自动探测内核锁并无锁 CAS 恢复；
	// - 也可显式调用 q.Recover() 立即扫描修复；
	// - 所有进程退出后重启挂载，Byte 1 全局哨兵锁会在 0ms 内触发冷重启修复并保留全部已提交数据。
	repaired, err := q.Recover()
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	_ = q.Push(ctx, 100)
	fmt.Printf("repaired=%d stats=%+v\n", repaired, q.Stats())
}
```

## 队列模式选型指南

| 队列与模式 | 底层布局 | 并发模型 | Overwrite | 单条上限 `MaxMessageSize()` | `Stats().Len` / `Cap` 语义 |
|---|---|---|---|---|---|
| `Ring[T]` + `ModeSPSC`（默认） | 连续 `[cap]T` | Wait-Free，1P1C | 否 | `unsafe.Sizeof(T)` | **元素/槽位数** |
| `Ring[T]` + `ModeSPSC` + `WithOverwrite(true)` | 62 位单调 `seq` + `owner` 槽 | Lock-Free，1P1C | 是 | `unsafe.Sizeof(T)` | **元素/槽位数** |
| `Ring[T]` + `ModeMPMC` | 2x 步进 Vyukov 槽 | Lock-Free，MPMC | 否 | `unsafe.Sizeof(T)` | **元素/槽位数** |
| `ByteRing` + `ModeSPSC`（默认） | 8B 对齐变长帧 | Wait-Free，1P1C | 否 | `cap/2 - 8` | **字节数** |
| `ByteRing` + `ModeSPSC` + `WithOverwrite(true)` | 固定槽位 62 位状态机 | Lock-Free，1P1C | 是 | `WithMaxMessageSize`（默认 4096） | **槽位数** |
| `ByteRing` + `ModeMPSC` | Aeron 风格 16B 对齐变长帧 | Lock-Free，MPSC | 否 | `cap/2 - 16`（上限 `256MB-16`） | **字节数** |
| `ByteRing` + `ModeMPMC` | 固定槽位 2x Vyukov | Lock-Free，MPMC | 否 | `WithMaxMessageSize`（默认 4096） | **槽位数** |

> **角色独占**：开启 `WithAutoRecover`（默认）时，`ModeSPSC` 的生产者/消费者角色与 `ModeMPSC` 的消费者角色在所有挂载句柄间独占——句柄首次执行对应方向的操作时认领角色，其它存活句柄再执行同方向操作返回 `ErrRoleTaken`；持有者 `Close()` 或进程崩溃后角色自动释放/被接管。同一句柄内的单生产者/单消费者约束仍由调用方保证（同一句柄不要从多个 goroutine 并发写或并发读）。关闭 `WithAutoRecover` 时无法仲裁角色，完全由调用方保证。

## API 速查

### 底层映射与类型工具

- `OpenRegion(size int64, opts ...Option) (*Region, error)`：`Bytes()`、`Size()`、`Path()`、`Created()`、`Reset()`、`Flush()`、`Close()`、`Unlink()`
- `Remove(name string, opts ...Option) error`：删除底层共享内存文件
- `New[T any](opts ...Option) (*Object[T], error)`：`Data()`、`Reset()`、`Flush()`、`Close()`、`Unlink()`、`Created()`、`Size()`、`Path()`、`Region()`
- `ValidateType[T any]() error` / `Sizeof[T any]() (int, error)` / `TypeHash[T any]() uint64`

### 环形无锁队列

- **`Ring[T]`**：`NewRing[T](capacity, opts...)`、`AttachRing[T](opts...)`、`TryPush`、`TryPop`、`Push(ctx, v)`、`Pop(ctx)`、`TryPushBatch`、`TryPopBatch`、`TryReserve`、`Reserve(ctx)`、`TryPeek`、`Peek(ctx)`、`Recover()`、`Stats()`、`ActiveWorkers()`、`Reset()`、`Flush()`、`Close()`、`Unlink()`
  - 零拷贝值句柄：`WriteSlot[T]`（`Valid()`、`Value()`、`Commit() error`、`Cancel()`）、`ReadSlot[T]`（`Valid()`、`Value()`、`Release()`）—— 24B 值句柄零堆分配，创建后请勿值拷贝，跨函数请传指针
- **`ByteRing`**：`NewByteRing(bufferBytes, opts...)`、`AttachByteRing(opts...)`、`MaxMessageSize()`、`TryPush`、`Push(ctx, msg)`、`TryPushBatch`、`TryPop(dst)`、`Pop(ctx, dst)`、`TryPopAlloc()`、`PopAlloc(ctx)`、`TryPopBatch(maxCount)`、`TryConsumeBatch(maxCount, fn)`、`TryReserve(size)`、`Reserve(ctx, size)`、`TryPeek()`、`Peek(ctx)`、`Recover()`、`Stats()`、`ActiveWorkers()`、`Reset()`、`Flush()`、`Close()`、`Unlink()`
  - 零拷贝值句柄：`WriteReservation`（`Valid()`、`Bytes()`、`Commit()`、`CommitLen(n)`、`Cancel()`）、`ReadView`（`Valid()`、`Bytes()`、`Release()`）—— 40B 值句柄零堆分配（三下标切片 `cap == len`），创建后请勿值拷贝，跨函数请传指针
- **生命周期语义**：
  - `Stats()` 不发起系统调用，对 `nil` / 已关闭句柄安全（仅返回静态字段）；存活句柄数改由 `ActiveWorkers()` 获取（会探测内核锁）。
  - `Reset()` 丢弃全部未消费数据、清零计数与数据区，但**保持游标单调**（Head 推进到 Tail），因此其它挂载句柄的本地游标缓存依然有效；不得与进行中的读写并发，本句柄存在未提交预留/未释放借用时返回 `ErrAlreadyReserved` / `ErrAlreadyPinned`。
  - `Close()` 可与其它 goroutine 上进行中的操作并发：解除映射会延迟到最后一个进行中的操作返回，之后的操作一律返回 `ErrClosed`。

### Option 选项

| 选项 | 适用范围 | 默认值 | 说明 |
|---|---|---|---|
| `WithName(name)` | 通用 | 类型名（具名 `T`） | 共享内存逻辑名称（匿名类型 / `Region` / `ByteRing` 必填） |
| `WithFinder(fn)` | 通用 | 平台默认路径（可用环境变量 `SHM_DIR` 覆盖目录） | 自定义路径映射函数（传入 `nil` 返回 `ErrInvalidOption`）；名称必须是不含 `..` 的本地相对路径 |
| `WithForce(bool)` | 通用 | `false` | 尺寸/头/布局不匹配或损坏时强制清零重建（完全匹配时保留数据）；仍有其它存活句柄挂载时拒绝重建并返回 `ErrBusy` |
| `WithPerm(mode)` | 通用 | `0600` | Unix 文件权限；显式指定且新建时自动补 `fchmod` 避开 `umask` |
| `WithSyncOnClose(bool)` | 通用 | `false` | `Close()` 时是否强制同步刷盘 |
| `WithPreallocate(bool)` | 通用 | Linux `true` | Linux 创建/扩容时调用 `fallocate` 预分配（不支持的 FS 自动降级） |
| `WithCreateOnly(bool)` | 通用 | `false` | 仅新建，已存在返回 `ErrAlreadyExists` |
| `WithOpenOnly(bool)` | 通用 | `false` | 仅挂载已有文件，不存在返回 `ErrNotFound` |
| `WithReadOnly(bool)` | 仅 `Region`/`Object` | `false` | 只读映射，写/Reset/Flush 返回 `ErrReadOnly` |
| `WithMode(mode)` | 仅队列 | `ModeSPSC` | 并发模式：`ModeSPSC`、`ModeMPSC`（仅 `ByteRing`）、`ModeMPMC` |
| `WithOverwrite(bool)` | 仅队列 | `false` | 队满覆写最旧数据（仅 `ModeSPSC` 支持） |
| `WithMaxMessageSize(n)` | 仅队列 | 固定槽 `4096` / 变长自动 | `ByteRing` 单条消息载荷上限 |
| `WithSlotCount(n)` | 仅队列 | 自动折算 | 固定槽位 `ByteRing` 显式覆盖槽位数（2 的幂 ≥ 2） |
| `WithPaddedSlots(bool)` | 仅队列 | `false` | 槽位按 128B 缓存行对齐，缓解多核伪共享 |
| `WithBackoff(cfg)` | 仅队列 | `32/16/50µs/1ms` | 三阶段自适应退避（Spin → `Gosched` → 指数 Timer + `ctx`）；字段为 `0` 取默认值，`SpinCount`/`YieldCount` 为负数表示跳过该阶段 |
| `WithAutoRecover(bool)` | 仅队列 | `true` | 是否开启基于内核字节范围活体锁的崩溃自动恢复 |
| `WithRecoveryConfig(cfg)` | 仅队列 | `64 / 128` | `CheckThreshold`、`MaxWorkers`（`Attach*` 传 `0` 自动继承）；`StallTimeout` 已废弃并被忽略（判活只依赖内核锁，不再有基于超时的猜测式恢复） |

### 常见错误码（20 个 Sentinel Errors）

| 错误 | 触发说明 |
|---|---|
| `ErrInvalidType` | `T` 包含指针/引用类型或为零尺寸类型 |
| `ErrInvalidSize` | 尺寸 ≤ 0、容量非 2 的幂或过小、32 位溢出、文件大小不匹配（`!force`）、负数预留、`CommitLen` 越界（保留原预留） |
| `ErrInvalidOption` | 选项冲突或非法：非法名称（绝对路径、`..` 逃逸、NUL 等）、`nil` Finder、`CreateOnly`+`OpenOnly`、`ReadOnly`+`Force`、模式/Overwrite 组合非法、`MaxWorkers` 超限、匿名类型缺少 `WithName` |
| `ErrBusy` | `WithForce(true)` 需要重建，但仍有其它存活句柄挂载该文件 |
| `ErrRoleTaken` | SPSC 生产/消费角色或 MPSC 消费角色已被其它存活句柄持有 |
| `ErrSystemCall` | 底层 OS 系统调用失败包装 |
| `ErrClosed` | 操作已关闭的句柄 |
| `ErrReadOnly` | 对只读映射执行写、`Reset` 或 `Flush` |
| `ErrAlreadyExists` | `WithCreateOnly(true)` 且目标已存在 |
| `ErrNotFound` | `WithOpenOnly(true)` / `Attach*` 且目标不存在 |
| `ErrCorrupted` | Header 魔数、版本、字节序、`State`、偏移或 CRC32 异常；队列中读到非法帧头或超过 `MaxMessageSize()` 的存储长度 |
| `ErrLayoutMismatch` | 队列模式、标志、`MaxWorkers`、容量、槽参数或 `TypeHash` 冲突 |
| `ErrFull` / `ErrEmpty` | 非阻塞写满 / 读空 |
| `ErrSlotPinned` | SPSC Overwrite 模式下最旧槽位被存活消费端 `Peek` 钉住 |
| `ErrMessageTooLarge` | `ByteRing` 写入或预留长度超过 `MaxMessageSize()` |
| `ErrBufferTooSmall` | `ByteRing.TryPop(dst)` 缓冲区不足（所有模式下均不消耗消息） |
| `ErrAlreadyReserved` / `ErrAlreadyPinned` | SPSC 句柄存在未提交预留或未释放借用 |
| `ErrTooManyWorkers` | 并发挂载活跃句柄已占满全部 `MaxWorkers` 个活体锁槽位 |

## 跨平台支持矩阵

| 维度 | Linux | macOS | Windows | FreeBSD |
|---|---|---|---|---|
| 默认路径（`SHM_DIR` 优先） | `/dev/shm`（不可写降级 `os.TempDir()`） | `os.TempDir()` | `os.TempDir()` | `os.TempDir()` |
| 空间预分配 | `fallocate`（不支持 FS 自动降级） | `ftruncate` | `SetFilePointer` + `SetEndOfFile`（64 位） | `ftruncate` |
| 字节范围活体锁 | `F_OFD_SETLK` / `F_OFD_GETLK`（`EINVAL` 降级 `F_SETLK`） | `inodeLockTable` + POSIX `F_SETLK` / `F_GETLK` | `LockFileEx` / `UnlockFileEx` | `inodeLockTable` + POSIX `F_SETLK` |
| 显式 `Flush()` | `msync(MS_SYNC)` | `msync(MS_SYNC)` | `FlushViewOfFile` + `FlushFileBuffers` | `msync(MS_SYNC)` |
| 文件权限与句柄 | `O_CLOEXEC` + 默认 `0600` + `fchmod` | `O_CLOEXEC` + 默认 `0600` + `fchmod` | `UTF16PtrFromString` + `FILE_SHARE_DELETE` | `O_CLOEXEC` + 默认 `0600` + `fchmod` |
| 缓存行对齐 | 128B | 128B（匹配 Apple Silicon） | 128B | 128B |

## 性能基准

测试环境：`linux/amd64`（`Intel(R) Xeon(R) CPU @ 2.00GHz, 4 vCPU`），命令 `go test -bench=. -benchmem -benchtime=200ms -run=^$ ./...`：

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkObjectReset` | 33.21 | 0 | 0 |
| `BenchmarkRingSPSCNormalSingle` | 66.84 | 0 | 0 |
| `BenchmarkRingSPSCNormalBatch`（32 条） | 108.5 | 0 | 0 |
| `BenchmarkRingSPSCOverwrite` | 133.8 | 0 | 0 |
| `BenchmarkRingMPMCSingle` | 120.4 | 0 | 0 |
| `BenchmarkRingMPMCPadded` | 119.8 | 0 | 0 |
| `BenchmarkRingMPMCBatch`（32 条） | 1640 | 0 | 0 |
| `BenchmarkByteRingSPSCPushPop`（64B） | 96.20 | 0 | 0 |
| `BenchmarkByteRingSPSCConsumeBatch`（16×64B） | 1017 | 0 | 0 |
| `BenchmarkByteRingMPSCPushPop`（64B） | 194.7 | 0 | 0 |
| `BenchmarkByteRingMPMCPushPop`（64B） | 151.5 | 0 | 0 |
| `BenchmarkRingSPSCNormalZeroCopy`（`Reserve`+`Peek`） | 120.5 | 0 | 0 |
| `BenchmarkRingMPMCZeroCopy`（`Reserve`+`Peek`） | 179.5 | 0 | 0 |
| `BenchmarkByteRingSPSCZeroCopy`（`Reserve`+`Peek`） | 206.1 | 0 | 0 |
| `BenchmarkByteRingMPSCZeroCopy`（`Reserve`+`Peek`） | 292.5 | 0 | 0 |
| `BenchmarkByteRingMPMCZeroCopy`（`Reserve`+`Peek`） | 250.6 | 0 | 0 |

> 注：所有热路径——包括单条读写、批量读写、`TryConsumeBatch`、`Object.Reset` 以及全模式零拷贝句柄 `TryReserve`/`TryPeek`——均为 **0 B/op、0 allocs/op**。

## 跨进程与容器运维注意事项

1. **`Close()` 与 `Unlink()` 分离**：`Close()` 仅解除当前进程映射并释放自身活体锁，数据保留供其他进程读写或热接管。请仅在全部参与进程退出后调用 `Unlink()` / `Remove()`，以免引发 inode 脑裂；Windows 上还需全员 `Close()` 后才允许以同名重建。
2. **`WithForce(true)` 仅在无存活对端时生效**：需要重建（尺寸/布局不匹配或损坏）时会先确认没有其它存活句柄，否则返回 `ErrBusy`，避免截断仍被映射的文件导致对端 `SIGBUS` 或数据被静默清空。
3. **Docker / K8s `/dev/shm` 容量陷阱**：容器默认 `/dev/shm` 仅 64MB。Linux 默认开启 `WithPreallocate(true)`（`fallocate`），空间不足会在启动期直接返回 `ENOSPC` 而非运行时触发延迟 `SIGBUS`。
4. **跨容器共享**：需共享 IPC 命名空间（`--ipc=container:...`）或通过 `WithFinder` 指向共同挂载的 `emptyDir(medium: Memory)` 目录。
5. **跨 OS 用户共享**：Unix 默认权限 `0600`；跨用户/同组协作时显式传 `WithPerm(0660)`（创建时自动 `fchmod` 绕开 `umask`）。
6. **跨语言与 32/64 位混部**：推荐使用 `ByteRing`（固定位宽头 + 字节序魔数校验）。
7. **文件格式版本**：`Object[T]` 文件现带 64B 头（魔数、版本、`TypeHash`、尺寸），队列头升级为 v2（新增角色与 MPSC 日志字段）；旧版本创建的文件需用 `WithForce(true)` 重建。

## 开发与测试

```bash
make test   # 运行全量单元测试、-race 并发压测、多进程 IPC 与真实 SIGKILL 崩溃恢复测试
make vet    # 在 linux/darwin(amd64+arm64)/windows(amd64+arm64)/freebsd 上执行 go vet & go build
make bench  # 运行性能与内存分配基准测试
```

完整架构评审、二进制布局、并发证明与崩溃恢复设计见 [`docs/design.md`](docs/design.md)。

## License

MIT

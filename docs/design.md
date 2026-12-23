# `shm` 项目重构与共享内存环形无锁队列架构设计

> 本文档固化了对 `github.com/eslizn/shm` 仓库的全面代码 Review 结论、对抗式并发自审修正、跨容器/跨进程崩溃自动恢复机制、Windows/macOS/Linux 三平台完整适配、无锁高性能架构保障与重构蓝图，作为后续分阶段编码与验收的唯一依据。

---

## 背景与目标

本次演进聚焦以下核心目标：

1. **新增基于共享内存的环形无锁队列支持**：提供无锁、高吞吐、低延迟、支持跨进程/跨容器协同的无锁队列能力。
2. **分析并优化现有共享内存挂载功能**：修复跨平台兼容性缺陷、多进程初始化竞态、内存拷贝/对齐隐患，提升 API 安全性与编码优雅性。
3. **整体 Review 优化**：清理工程配置、依赖、边界处理与测试遗留问题，对齐业界共享内存/mmap 库通用实践。
4. **跨容器/跨进程崩溃自动恢复**：在零后台心跳协程、零热路径额外开销前提下，彻底消除进程 `SIGKILL` / OOM / `TerminateProcess` 导致的队列永久卡死。
5. **Windows / macOS / Linux 三平台一致适配**：保证文件映射、大小调整、原子锁、活体探测、刷盘持久化与 `go vet` 静态检查在三平台（兼顾 FreeBSD）行为高度一致。
6. **无锁与极致高性能保障**：严格分离热路径与冷路径，做到热路径 0 系统调用、0 堆分配、0 互斥锁、128B 缓存行隔离与批量/零拷贝支持。

### 已确认需求汇总

| 维度 | 决策 |
|---|---|
| 并发模式 | 同时支持 **SPSC**（单生产单消费）、**MPSC**（多生产单消费）、**MPMC**（多生产多消费） |
| 数据形态 | 同时支持定长泛型队列 **`Ring[T]`**（零序列化 POD 类型）与字节消息队列 **`ByteRing`**（`[]byte` 消息帧，统一 `bufferBytes` 入参语义，支持一行 Option 切换模式） |
| 队列能力 | 热接管校验与自动发现（`AttachRing[T]` / `AttachByteRing`）、批量读写（`TryPushBatch` / `TryPopBatch` / `TryConsumeBatch`）、带 `context.Context` 自适应阻塞读写、零拷贝借用（`Reserve`/`Commit`/`CommitLen`/`Cancel`、`Peek`/`Release`）、SPSC 队满覆写最旧数据（`Overwrite`） |
| 崩溃自动恢复 | 基于**内核字节范围活体锁**的零后台心跳协程、零热路径开销方案，同时支持**在线热恢复**与**冷重启修复**（零僵尸误判），并提供显式 `Recover()` 入口 |
| 三平台适配 | 完整适配 **Linux / macOS / Windows**（兼容 FreeBSD）：统一语义、平台最优锁与预分配、全平台 `go vet` 与 `go build` 零错误零警告 |
| 无锁高性能 | 热路径 0 系统调用 / 0 堆分配 / 0 互斥锁；128B 缓存行对齐隔离；SPSC 本地游标缓存；批量单 Store / 单 CAS 摊销；`unsafe.Add` 无边界检查索引 |
| 现有 API 演进 | **彻底重构为句柄对象 API（接受 Breaking Change）**：`New[T]` 直接返回 `*Object[T]`，提供 `.Data()` / `.Reset()` / `.Flush()` / `.Close()` / `.Unlink()` 等方法 |
| 模块与依赖 | 修复 `go.mod` 为 `module github.com/eslizn/shm`，移除已归档的 `github.com/pkg/errors`，改用 Go 1.23 标准库 `errors` / `fmt.Errorf("%w")` / `errors.Join` |
| 权限与刷盘惯例 | Unix 默认文件权限 `0600`（目录 `0755`），显式指定 `WithPerm` 创建时自动 `Fchmod` 避开 `umask` 降权；`Close()` 默认不强制 `msync(MS_SYNC)`（可按需开启 `WithSyncOnClose(true)` 或显式调用 `Flush()`）；`Close()` 与 `Unlink()` 职责分离 |
| 空间预分配 | Linux 创建/扩容默认调用 `unix.Fallocate` 预分配物理空间（防 `/dev/shm` 稀疏 `ftruncate` 引发延迟 `SIGBUS`），提供 `WithPreallocate(bool)` 可关闭 |

---

## 一、现状全面 Review 清单

### 1.1 高危 Bug 与跨平台兼容性问题（P0）

| 优先级 | 位置 | 问题描述 | 风险与影响 |
|---|---|---|---|
| **P0** | [go.mod](file:///home/antigravity/eslizn/shm/go.mod#L1) | 模块声明为 `module shm`，与 [README.md](file:///home/antigravity/eslizn/shm/README.md#L12) 及仓库路径 `github.com/eslizn/shm` 不匹配 | 外部执行 `go get github.com/eslizn/shm` 直接因 module path mismatch 失败 |
| **P0** | [shm_windows.go](file:///home/antigravity/eslizn/shm/shm_windows.go#L10-L35) | `windows.CreateFile` 返回的句柄 `fp` **从未关闭**，且共享模式缺少 `FILE_SHARE_DELETE` | Windows 内核句柄永久泄漏，文件被锁定难以清理或删除 |
| **P0** | [shm_windows.go](file:///home/antigravity/eslizn/shm/shm_windows.go#L24-L34) | `CreateFileMapping` 传 `maxSizeHigh=0, maxSizeLow=uint32(size)`，且**完全忽略现有文件大小校验与 `options.force` 缩容** | ≥4GB 尺寸静默截断；与 Unix 行为严重不一致（不返回 `ErrInvalidSize`，也不支持缩容截断） |
| **P0** | [shm_windows.go](file:///home/antigravity/eslizn/shm/shm_windows.go#L45) | `return unsafe.Pointer(addr), nil` | `GOOS=windows GOARCH=amd64 go vet ./...` 直接报错：`possible misuse of unsafe.Pointer` |
| **P0** | [shm_unix.go](file:///home/antigravity/eslizn/shm/shm_unix.go#L13-L47) | `Open` → `Fstat` → `Ftruncate` → `Mmap` **无文件锁保护** | 多进程并发首次启动存在 TOCTOU 竞态，可能重复截断或映射到 0 字节文件触发 **`SIGBUS`** |
| **P0** | [shm.go](file:///home/antigravity/eslizn/shm/shm.go#L44-L58), [shm.go](file:///home/antigravity/eslizn/shm/shm.go#L61-L75) | `Flush(*p)` 与 `Close(*p)` 将 `*p` **按值传参**给 `Sizeof(any)`；`Memset` 执行 `*p = *new(T)` | 大对象（如 100MB）会在 Go 堆上分配并整块拷贝，且与其他写入方构成数据竞争；`Memset(nil)` 直接 panic |
| **P0** | [shm.go](file:///home/antigravity/eslizn/shm/shm.go#L86-L110) | `Sizeof` 手算结构体对齐，未处理 Go 尾部零尺寸字段填充规则（如 `struct{ A int64; _ struct{} }`：`unsafe.Sizeof` 为 16，手算为 8） | 实际映射字节数小于结构体真实尺寸，读写尾字段越界导致内存破坏 / `SIGSEGV` |
| **P0** | [shm_unix.go](file:///home/antigravity/eslizn/shm/shm_unix.go#L58-L64), [shm_windows.go](file:///home/antigravity/eslizn/shm/shm_windows.go#L55-L61) | `free()` 先调用 `flush()`，若 `flush()` 失败则直接 `return`，跳过 `MunmapPtr` / `UnmapViewOfFile` | 刷盘失败路径导致虚拟内存映射永久泄漏 |

### 1.2 编码优雅性、边界条件与工程规范问题（P1 / P2）

1. **裸指针 `*T` API 固有缺陷**（[shm.go](file:///home/antigravity/eslizn/shm/shm.go#L19-L75)）：
   - `Close` 中 `p = nil`（[shm.go](file:///home/antigravity/eslizn/shm/shm.go#L73)）仅为局部值拷贝赋值，对调用方完全无效；无法防重复 `Close`（二次 `munmap` 可能误卸载已被复用的虚拟地址），也无法防误传普通堆指针。
   - 无法保存底层句柄元数据（实际映射大小、文件路径、`created` 标志、Windows `fp` 句柄用于 `FlushFileBuffers`）。
   - 缺少清理共享内存文件的 `Unlink()` / `Remove()` 能力。
   - [README.md](file:///home/antigravity/eslizn/shm/README.md#L25-L45) 示例代码存在三处错误：`Value int` 会被当前 `Sizeof` 拒绝（报 `ErrInvalidType`）；`defer obj.Close()` 无法编译；`shm.Memset(obj)` 无返回值却紧跟 `if err != nil`。
2. **`Sizeof` 与 `New` 边界疏漏**（[shm.go](file:///home/antigravity/eslizn/shm/shm.go#L19-L41), [shm.go](file:///home/antigravity/eslizn/shm/shm.go#L78-L125)）：
   - `Sizeof(nil)` 会 nil 指针 panic；匿名类型/切片/指针报错时 `ref.Name()` 为空字符串（应使用 `ref.String()`）。
   - 匿名结构体或数组未传 `WithName` 时 `typ.Name()` 为 `""`，会尝试打开 `/dev/shm` 目录报 `EISDIR`。
   - 零尺寸类型（如 `struct{}`）未拦截，导致 `Mmap(..., 0, ...)` 报错且 `&mapping[0]` 存在越界风险。
   - `int`、`uint`、`complex64`、`complex128` 被错误拒绝。
   - `os.MkdirAll(..., os.ModePerm)` 使用 `0777` 过于宽松，应收紧为 `0755`。
3. **Unix / Windows 实现细节问题**：
   - [shm_unix.go](file:///home/antigravity/eslizn/shm/shm_unix.go#L1)：build tag `//go:build linux || darwin || freebsd` 可升级为 Go 1.19+ 标准 `//go:build unix`；保留映射 `[]byte` 改用更通用的 `unix.Munmap(data)` 而非 `unix.MunmapPtr`。
   - [shm_unix.go](file:///home/antigravity/eslizn/shm/shm_unix.go#L14-L41)：`unix.Open` 缺少 `unix.O_CLOEXEC`（防 fork/exec fd 泄漏）；权限硬编码 `0666` 过于宽松；`Ftruncate` 后的 `unix.Seek(fd, 0, 0)` 与第二次 `unix.Fstat` 均无实际作用；`ErrSystemCall` 包装不统一；`Close` 默认强制 `MS_SYNC` 在 macOS/磁盘挂载路径代价过高。
   - [shm_windows.go](file:///home/antigravity/eslizn/shm/shm_windows.go#L12)：`windows.StringToUTF16Ptr` 遇 NUL 字节会 panic，应改为 `windows.UTF16PtrFromString`；需补齐 `@TODO FlushFileBuffers`（[shm_windows.go](file:///home/antigravity/eslizn/shm/shm_windows.go#L50)）。
   - [shm_linux.go](file:///home/antigravity/eslizn/shm/shm_linux.go#L5-L9)：通过 `init()` 改写全局函数变量 `defaultFinder`，且未判断 `/dev/shm` 是否存在/可写（受限容器环境可能失效），应改为按平台实现函数并支持自动降级到 `os.TempDir()`。
   - [options.go](file:///home/antigravity/eslizn/shm/options.go#L28-L32)：`WithFinder(nil)` 未校验，后续调用会 panic。
4. **依赖与测试问题**：
   - [go.mod](file:///home/antigravity/eslizn/shm/go.mod#L6)：`github.com/pkg/errors` 已归档停止维护，可直接替换为标准库（除 `golang.org/x/sys` 外实现零第三方运行时依赖）。
   - [shm_test.go](file:///home/antigravity/eslizn/shm/shm_test.go)：运行测试后遗留 `/dev/shm/test` 和 `/dev/shm/testStruct`；`TestMemset`（[shm_test.go](file:///home/antigravity/eslizn/shm/shm_test.go#L68-L76)）与 `BenchmarkMemset`（[shm_test.go](file:///home/antigravity/eslizn/shm/shm_test.go#L112-L118)）未调用 `Close` 泄漏映射；缺少异常路径、`WithForce`、`Flush` 及跨进程测试。

---

## 二、总体架构与文件规划

整体采用三层架构，全部统一位于 `package shm`（单包引入、公共 Option 无缝复用）：

```mermaid
flowchart TD
    subgraph API["上层数据结构 API (package shm)"]
        Obj["Object[T]<br/>类型安全共享对象句柄"]
        Ring["Ring[T]<br/>定长泛型无锁环形队列<br/>(SPSC / SPSC-Overwrite / MPMC)"]
        ByteRing["ByteRing<br/>字节消息无锁环形队列<br/>(SPSC / SPSC-Overwrite / MPSC / MPMC)"]
    end

    subgraph Support["公共支撑层"]
        POD["pod.go<br/>POD 校验 + reflect.TypeFor + TypeHash"]
        Opts["options.go<br/>分层类型安全 Option / RingOption"]
        Header["ring_header.go<br/>2560B 缓存行对齐头 + WorkerTable + CRC32"]
        Recovery["ring_recovery.go<br/>Worker 注册 / 活体探测 / 冷热无锁自动恢复"]
        Backoff["backoff.go<br/>三阶段自适应退避 + Context"]
        Errs["errors.go<br/>17 个 Sentinel Errors"]
    end

    subgraph Core["底层共享内存挂载与内核锁层"]
        Region["Region<br/>动态大小字节映射句柄<br/>(幂等 Close / 零分配 Reset / Flush / Unlink)"]
        Unix["region_unix.go (//go:build unix)<br/>O_CLOEXEC + Fallocate + Fchmod + Mmap"]
        Win["region_windows.go (//go:build windows)<br/>64位大小 + SetEndOfFile + FlushFileBuffers"]
        LockLinux["lock_linux.go<br/>F_OFD_SETLK / F_OFD_GETLK (降级 F_SETLK)"]
        LockUnix["lock_other_unix.go<br/>inodeLockTable + localWorkers + F_SETLK"]
        LockWin["lock_windows.go<br/>LockFileEx / UnlockFileEx"]
    end

    Obj --> Region
    Obj --> POD
    Ring --> Region
    Ring --> POD
    Ring --> Header
    Ring --> Recovery
    Ring --> Backoff
    ByteRing --> Region
    ByteRing --> Header
    ByteRing --> Recovery
    ByteRing --> Backoff
    Recovery --> LockLinux
    Recovery --> LockUnix
    Recovery --> LockWin
    Region --> Unix
    Region --> Win
    Unix --> LockLinux
    Unix --> LockUnix
    Win --> LockWin
    Opts -.-> Region
    Opts -.-> Ring
    Opts -.-> ByteRing
    Errs -.-> Core
    Errs -.-> Support
    Errs -.-> API
```

### 文件规划清单

| 文件 | 职责 |
|---|---|
| `errors.go` | 统一定义 17 个 sentinel errors（基于标准库 `errors.New`） |
| `options.go` | 分层类型安全 `Option` 与 `RingOption` 接口、`RecoveryConfig` 及全部选项构造函数 |
| `pod.go` | `ValidateType[T]()`、`Sizeof[T]()`、`TypeHash[T]()`（POD 校验与跨独立二进制结构哈希） |
| `region.go` | `Region` 句柄与 `OpenRegion` / `Remove`、`Bytes` / `Size` / `Path` / `Created` / `Reset` / `Flush` / `Close` / `Unlink` |
| `region_unix.go` | `//go:build unix`：带 `O_CLOEXEC`、`Fallocate`（Linux）、`Fchmod`（显式权限）、`Mmap`/`Munmap` 的底层实现 |
| `region_linux.go` | Linux 默认 `defaultFinder`（优先 `/dev/shm`，不可写/不存在时降级 `os.TempDir()`）及 `fallocate` 预分配封装 |
| `region_other_unix.go` | `//go:build unix && !linux`：默认 `os.TempDir()` 及空操作 `preallocate` |
| `region_windows.go` | `//go:build windows`：`UTF16PtrFromString`、`FILE_SHARE_DELETE`、64 位尺寸、`SetEndOfFile`、`FlushFileBuffers`、合规指针转换、防句柄/映射泄漏 |
| `lock_linux.go` | Linux 字节范围锁：`F_OFD_SETLK` / `F_OFD_GETLK`（Open File Description 锁，同进程多句柄天然隔离），旧内核/seccomp 报错时自动降级 `F_SETLK` |
| `lock_other_unix.go` | `//go:build unix && !linux`（macOS / FreeBSD）：进程内按 `(dev, ino)` 引用计数的 `inodeLockTable` + `localWorkers` 128-bit 位图 + POSIX `F_SETLK` / `F_GETLK`，彻底解决同进程多句柄 POSIX 锁自不冲突与关闭误释放问题 |
| `lock_windows.go` | `//go:build windows`：原生句柄级 `LockFileEx` / `UnlockFileEx` 字节范围锁及非阻塞试探判活 |
| `object.go` | 重构后的 `Object[T]` 与 `New[T](opts ...Option) (*Object[T], error)` |
| `backoff.go` | `BackoffConfig` 与三阶段自适应退避器（Spin → `runtime.Gosched()` → 指数 Timer + `ctx.Done()`） |
| `ring_header.go` | 2560B（2.5KB）128B 缓存行对齐共享头、`WorkerTable`、CRC32 校验、初始化状态机、Attach 自动发现与热接管校验 |
| `ring_recovery.go` | Worker 槽注册/注销、内核字节范围锁活体探测、冷重启全量扫描修复、在线无锁 CAS 恢复与 2ns 极限窗口兜底、`Recover()` 显式入口 |
| `ring.go` | `Ring[T]` 对外类型、`NewRing[T]`、`AttachRing[T]`、`WriteSlot[T]`、`ReadSlot[T]`、`RingStats` 及公共调度 |
| `ring_spsc.go` | `Ring[T]` SPSC 核心实现（普通 Wait-Free + 本地游标缓存；Overwrite 62 位单调状态机 + `owner` 令牌） |
| `ring_mpmc.go` | `Ring[T]` MPMC 核心实现（2x 步进改进版 Vyukov、安全 `Cancel()`、单 CAS 批量预留、可选 128B 槽位填充、`owner` 令牌） |
| `bytering.go` | `ByteRing` 对外类型、`NewByteRing`、`AttachByteRing`、`WriteReservation`、`ReadView` 及公共调度 |
| `bytering_spsc.go` | `ByteRing` SPSC 实现（普通 8B 对齐变长帧 + `FramePadding`；Overwrite 自动切固定槽位防 ABA/竞态） |
| `bytering_mpsc.go` | `ByteRing` MPSC 实现（Aeron 风格 16B 对齐变长帧：`Word0` + `Word1(ownerToken)`，支持 `CommitLen`、`FrameSkipped` 与消费端 `clear()` 归零） |
| `bytering_mpmc.go` | `ByteRing` MPMC 实现（运行时定长最大槽位 2x Vyukov，支持 `Cancel()`、批量与 `owner` 令牌） |
| `*_test.go` | 单元测试、`-race` 高并发压测、`exec.Command` 真实跨进程 IPC/热接管测试、真实 `SIGKILL` 崩溃自动恢复测试、Benchmark |

---

## 三、底层 `Region` 与重构后 `Object[T]` 详细设计

### 3.1 分层类型安全选项系统（`options.go`）

通过双接口区分作用域，**公共选项同时实现 `Option` 与 `RingOption`**，无需重复命名，同时在编译期阻止误用（例如把 `WithOverwrite` 或 `WithAutoRecover` 传给 `New[T]`）：

```go
type Option interface {
	applyRegion(*regionOptions)
}

type RingOption interface {
	applyRing(*ringOptions)
}

type RecoveryConfig struct {
	CheckThreshold int           // 默认 64：同一槽位/偏移连续卡滞多少次后触发内核活体探测
	StallTimeout   time.Duration // 默认 5s：用于 2ns 极限窗口兜底判死阈值（且须同时存在经内核证实已死的 worker）
	MaxWorkers     int           // 默认 128：并发活跃句柄（进程/实例）上限，对应 WorkerTable 槽位数
}
```

| 选项 | 适用接口 | 默认值 | 说明 |
|---|---|---|---|
| `WithName(name string)` | `Option` & `RingOption` | `""`（`New[T]` / `NewRing[T]` 对具名类型回退 `typ.Name()`；匿名类型/Region/ByteRing 必填） | 共享内存对象名 |
| `WithFinder(fn Finder)` | `Option` & `RingOption` | 平台 `defaultFinder` | 自定义文件路径解析；传入 `nil` 返回校验错误（不 panic） |
| `WithForce(force bool)` | `Option` & `RingOption` | `false` | 尺寸不匹配、Header 损坏或布局不匹配时强制清零重建；**完全匹配时保留已有数据** |
| `WithPerm(perm fs.FileMode)` | `Option` & `RingOption` | `0600` | Unix 文件权限；**显式传入**并在创建新文件时自动补一次 `unix.Fchmod(fd, uint32(perm))` 以绕开 `umask` 静默降权 |
| `WithSyncOnClose(sync bool)` | `Option` & `RingOption` | `false` | `Close()` 时是否强制执行 `Flush()` |
| `WithPreallocate(prealloc bool)` | `Option` & `RingOption` | Linux 为 `true` | 创建/扩容时在 Linux 调用 `unix.Fallocate(fd, 0, 0, size)` 预分配物理页；遇 `EOPNOTSUPP`/`ENOSYS`/`EINVAL` 等自动优雅降级；空间不足启动期立即返回 `ENOSPC` |
| `WithCreateOnly(createOnly bool)` | `Option` & `RingOption` | `false` | 仅新建（`O_EXCL` / `CREATE_NEW`），文件已存在返回 `ErrAlreadyExists` |
| `WithOpenOnly(openOnly bool)` | `Option` & `RingOption` | `false` | 仅挂载已有共享内存，不存在返回 `ErrNotFound` |
| `WithReadOnly(readOnly bool)` | 仅 `Option` | `false` | 只读映射（`PROT_READ` / `PAGE_READONLY`），写操作/Reset/Flush 返回 `ErrReadOnly` |
| `WithMode(mode RingMode)` | 仅 `RingOption` | `ModeSPSC` | 队列模式：`ModeSPSC`、`ModeMPSC`（仅 `ByteRing`）、`ModeMPMC` |
| `WithOverwrite(overwrite bool)` | 仅 `RingOption` | `false` | 队满覆写最旧数据（仅 `ModeSPSC` 支持） |
| `WithMaxMessageSize(bytes int)` | 仅 `RingOption` | `4096`（MPMC）/ 0（自动） | `ByteRing` 在 `ModeMPMC` 或 `ModeSPSC+Overwrite` 下的单条载荷上限；在变长模式下显式传入时校验 `<= cap/2 - headerSize` |
| `WithSlotCount(count uint64)` | 仅 `RingOption` | `0`（自动折算） | 固定槽位模式下显式覆盖槽位数量（2 的幂且 `>= 2`） |
| `WithPaddedSlots(padded bool)` | 仅 `RingOption` | `false` | `Ring[T]` MPMC/Overwrite 槽位步长按 128B 缓存行对齐，降低多核伪共享 |
| `WithBackoff(cfg BackoffConfig)` | 仅 `RingOption` | 默认三阶段参数 | 阻塞读写自旋/让出/休眠参数 |
| `WithAutoRecover(enabled bool)` | 仅 `RingOption` | `true` | 是否开启基于内核字节范围活体锁的跨进程/跨容器崩溃自动恢复 |
| `WithRecoveryConfig(cfg RecoveryConfig)` | 仅 `RingOption` | 默认阈值 `64` / `5s` / `128` | 崩溃探测触发阈值、2ns 极限窗口兜底超时与 `MaxWorkers` 槽上限 |

### 3.2 底层文件字节范围锁布局

共享内存底层文件在逻辑字节偏移 `0 .. 1+MaxWorkers` 上部署内核级**字节范围建议性锁**（不占用额外文件、不污染映射内存，进程崩溃时 OS 内核瞬间自动释放）：

| 字节偏移 | 锁类型 | 职责与语义 |
|---|---|---|
| Byte `0` | 排他锁（写）/ 共享锁（只读） | **初始化与热接管序列化锁**：保护 `fstat`/`ftruncate`/`fallocate`/`mmap`/`initFn` 原子完成 |
| Byte `1` | 常驻共享锁（活跃句柄持有） | **全局活体哨兵锁**：所有活跃句柄打开期间常驻 `LOCK_SH`；任意新句柄启动时非阻塞尝试 `LOCK_EX`——**一旦成功即 100% 证明当前集群/宿主机上 0 个存活对端**，立刻触发 0ms 冷重启扫描修复 |
| Bytes `2 .. 1+MaxWorkers` | 每句柄独占排他锁 | **Worker 活体槽位锁**：`workerSlot` 编号 `1..MaxWorkers`（对应字节偏移 `1 + workerSlot`）；对端判活只需对该字节执行非阻塞试探锁，抢到即 100% 确认原持有者已死 |

> **与内存映射完全正交**：Windows 的 `LockFileEx` 仅作用于 `ReadFile` / `WriteFile` 文件 I/O，与 `MapViewOfFile` 内存读写**完全正交互不干扰**；Linux / macOS / FreeBSD 的 POSIX / OFD 建议性锁同样与 `mmap` 内存页读写完全正交，因此**热路径永远不受任何文件锁影响**。

### 3.3 跨平台底层映射与原子初始化（`openRegionWithInit`）

`openRegionWithInit(path string, size int64, opt *regionOptions, initFn func(data []byte, created bool) error) (*Region, error)`：

1. **前置校验**：
   - 父目录按 `0755` 执行 `os.MkdirAll(filepath.Dir(path), 0755)`。
   - 32 位平台防溢出：校验 `size > 0 && uint64(size) <= uint64(math.MaxInt)`，否则返回 `ErrInvalidSize`。
   - `WithCreateOnly` 与 `WithOpenOnly` 同时为 `true` 时返回 `ErrInvalidSize`；`WithReadOnly` 与 `WithForce`/`WithCreateOnly` 同时为 `true` 时拒绝。
2. **Unix 实现（`region_unix.go`，`//go:build unix`）**：
   - `unix.Open(path, flags|unix.O_CLOEXEC, uint32(perm))`；`WithCreateOnly` 加 `O_CREAT|O_EXCL`，`WithOpenOnly` 不加 `O_CREAT`，`WithReadOnly` 用 `O_RDONLY`。
   - 若显式传入 `WithPerm(perm)` 且文件为新建，立即执行 `unix.Fchmod(fd, uint32(perm))` 避开 `umask`。
   - **保留已打开的 `fd` 至 `Region.Close()`**（供字节范围活体锁与 `F_OFD_SETLK` / `LockFileEx` 生命周期绑定；仅在 `Object[T]` / 普通 `Region` 无活体锁需求时可立即关闭或统一随 `Close()` 释放）。
   - 在 Byte `0` 排他锁保护下执行 `unix.Fstat`：
     - `stat.Size == 0`：只读模式报错；写模式扩容至 `size`（`Ftruncate` + 按需 `Fallocate`），置 `created = true`。
     - `stat.Size != size`：若 `!force` 返回包装了 `ErrInvalidSize` 的错误；若 `force` 先 `Ftruncate(fd, 0)` 清零再 `Ftruncate(fd, size)` + 按需 `Fallocate`，置 `created = true`。
     - 移除原代码冗余的 `unix.Seek(fd, 0, 0)` 与第二次 `unix.Fstat`。
   - 执行 `unix.Mmap(fd, 0, int(size), prot, unix.MAP_SHARED)`，保存完整 `data []byte` 切片。
   - **在 Byte `0` 锁内执行 `initFn(data, created)`**（含队列 Header 初始化/校验、Byte `1` 冷重启判定、Worker 活体槽位注册）。若初始化进程中途被 `SIGKILL`，OS 内核自动释放全部字节锁，后来者读到 `Header.State != StateReady` 可安全识别并重建。
   - `flush()` 调用 `unix.Msync(r.data, unix.MS_SYNC)`。
   - `close()` 使用 `atomic.Bool` 保证幂等；若开启 `syncOnClose` 先 `flush()`，无论 `flush()` 是否成功都必须执行 `unix.Munmap(r.data)` 并释放锁/`fd`，合并错误用 `errors.Join`。
   - **Linux 默认路径（`region_linux.go`）**：探测 `/dev/shm` 存在且可写，不可用时自动降级 `os.TempDir()`，不在 `init()` 中修改全局函数变量。
3. **Windows 实现（`region_windows.go`，`//go:build windows`）**：
   - 使用 `windows.UTF16PtrFromString(path)`（遇 NUL 返回错误而非 panic）。
   - `CreateFile` 启用 `FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE`，按需选择 `CREATE_NEW` / `OPEN_EXISTING` / `OPEN_ALWAYS`。
   - 获取 Byte `0` `windows.LockFileEx`（写模式 `LOCKFILE_EXCLUSIVE_LOCK`，只读共享锁），锁内 `GetFileSizeEx` 检查现有尺寸。
   - 需创建/强制重建时：通过 `SetFilePointerEx` + `SetEndOfFile` 调整为精确 64 位 `size`（`force` 时先截断至 0 确保清零再扩至 `size`）。
   - `CreateFileMapping` 正确拆分 `maxSizeHigh = uint32(size >> 32)` 与 `maxSizeLow = uint32(size)`，随后立即 `CloseHandle(mapping)`。
   - `MapViewOfFile` 返回 `addr uintptr`，使用合规转换 `unsafe.Slice((*byte)(unsafe.Add(nil, addr)), int(size))` 消除 `go vet` 的 `possible misuse of unsafe.Pointer` 警告。
   - **保留文件句柄 `fp` 在 `Region` 中**：既支撑 Byte `1..1+MaxWorkers` 的 `LockFileEx` 活体锁，又支持 `Flush()` 依次调用 `FlushViewOfFile` 与 `FlushFileBuffers(fp)`；`Close()` 无论 `Flush` 是否失败均保证执行 `UnlockFileEx`、`UnmapViewOfFile` 与 `CloseHandle(fp)` 并用 `errors.Join` 返回全部错误。

> **关于 `Close()` 与 `Unlink()` 职责分离**：`Close()` 仅解除当前进程映射并释放自身活体锁（幂等），底层文件与数据继续保留供其他进程使用或重启热接管；销毁文件须显式调用 `Unlink()` 或 `shm.Remove(name, opts...)`。

### 3.4 `Region`、`Object[T]` 与 `pod.go` API

```go
// region.go
type Region struct { ... }

func OpenRegion(size int64, opts ...Option) (*Region, error)
func Remove(name string, opts ...Option) error

func (r *Region) Bytes() []byte  // 已关闭返回 nil
func (r *Region) Size() int
func (r *Region) Path() string
func (r *Region) Created() bool
func (r *Region) Reset() error   // clear(r.data) 原地零分配清零；只读返回 ErrReadOnly；已关闭返回 ErrClosed
func (r *Region) Flush() error
func (r *Region) Close() error   // atomic.Bool 幂等关闭
func (r *Region) Unlink() error  // 删除底层共享内存文件

// object.go
type Object[T any] struct { ... }

func New[T any](opts ...Option) (*Object[T], error)

func (o *Object[T]) Data() *T    // 已关闭返回 nil
func (o *Object[T]) Reset() error
func (o *Object[T]) Flush() error
func (o *Object[T]) Close() error
func (o *Object[T]) Unlink() error
func (o *Object[T]) Created() bool
func (o *Object[T]) Size() int
func (o *Object[T]) Path() string
func (o *Object[T]) Region() *Region
```

#### `pod.go` 校验与跨进程类型哈希

- `Sizeof[T]()`：直接返回 `int(reflect.TypeFor[T]().Size())`，保证 100% 与编译器 `unsafe.Sizeof`（含 Go 尾部零尺寸字段填充）一致，且不触发值拷贝。
- `ValidateType[T]()`：
  - 允许所有**无指针值类型**：`bool`、`int`/`uint`、`int8..64`、`uint8..64`、`float32`/`float64`、`complex64`/`complex128`、固定长度数组 `[N]E`、纯值结构体（包括内嵌 `sync/atomic` 无指针标量类型如 `atomic.Uint64`）。
  - 拒绝：`string`、`slice`、`map`、`chan`、`func`、`interface`、`pointer`、`unsafe.Pointer`、`uintptr` 以及零尺寸类型（`size == 0`，如 `struct{}`），错误消息使用 `ref.String()` 避免匿名类型为空。
- `TypeHash[T]()`：对 `T` 执行递归 **FNV-1a 64-bit** 哈希，覆盖类型 `Kind`、总字节大小、对齐要求、数组长度，以及结构体每个字段的**字段名、字段偏移量（`field.Offset`）、字段类型递归哈希**。**刻意忽略包名与类型名**——允许两个独立二进制进程定义同构结构体进行无缝跨进程通信，同时精确拦截字节大小相同但字段不同的误挂载（返回 `ErrLayoutMismatch`）。

---

## 四、环形无锁队列统一二进制布局与热接管协议（`ring_header.go`）

### 4.1 2560 字节共享头（2.5KB，严格 128B 缓存行对齐）

采用 **128 字节缓存行对齐**（同时兼顾 x86_64 相邻行预取与 Apple Silicon 128B 缓存行），彻底隔离只读元数据、生产热行、消费热行、诊断分配行与冷路径 `WorkerTable`。所有 64 位原子字段偏移严格 8B/128B 对齐，兼容 32 位平台。

```text
+-------------------------------------------------------------------+ 0x000
| CL 0 (128B): 不可变元数据 + 初始化状态 + 校验和                       |
|   Magic[8]           : "SHMRING\0" (Ring[T]) / "SHMBYTE\0"        |
|   Version(u32)       : 1                                          |
|   Kind(u32)          : 1=Ring, 2=ByteRing                         |
|   Mode(u32)          : 1=SPSC, 2=MPSC, 3=MPMC                     |
|   Flags(u32)         : bit0=Overwrite, bit1=PaddedSlots,          |
|                        bit2=FixedSlot, bit3=AutoRecover           |
|   State(au32)        : 0=Uninit, 1=Initializing, 2=Ready          |
|   Endian(u32)        : 0x01020304 (字节序魔数校验)                  |
|   MaxWorkers(u32)    : 默认 128                                    |
|   WorkerTableOffset(u64): 512 (0x200)                             |
|   Capacity(u64)      : Ring[T] 槽位数 / ByteRing 缓冲字节数         |
|   SlotCount(u64)     : 固定槽位模式下的槽位数（变长模式下为 0）        |
|   ElemSize(u64)      : Ring[T] 元素大小 / ByteRing maxMessageSize  |
|   ElemAlign(u64)     : 元素对齐字节数                               |
|   SlotStride(u64)    : 槽位实际跨度字节数                           |
|   DataOffset(u64)    : 2560 (0xA00, 严格 128B 对齐)                |
|   TotalSize(u64)     : 映射文件总字节数                             |
|   TypeHash(u64)      : Ring[T] 的结构布局哈希（ByteRing 为 0）       |
|   Checksum(u32)      : CL0 元数据区 IEEE CRC32 (Checksum/State置0) |
|   Reserved[...]      : 填充至 128B                                 |
+-------------------------------------------------------------------+ 0x080 (128)
| CL 1 (128B): Producer 热缓存行                                     |
|   Tail(atomic.u64)                                                |
|   Dropped(atomic.u64)   // Overwrite 模式累计被淘汰消息数           |
|   Padding[112]                                                    |
+-------------------------------------------------------------------+ 0x100 (256)
| CL 2 (128B): Consumer 热缓存行                                     |
|   Head(atomic.u64)                                                |
|   Recovered(atomic.u64) // 崩溃自动恢复累计修复的槽位/帧数           |
|   Padding[112]                                                    |
+-------------------------------------------------------------------+ 0x180 (384)
| CL 3 (128B): Worker 分配器与诊断缓存行                              |
|   NextWorkerEpoch(atomic.u64) // 每次注册原子递增，拼装 ownerToken   |
|   CreatedAt(i64)              // UnixNano                         |
|   CreatorPID(i64)                                                 |
|   Padding[104]                                                    |
+-------------------------------------------------------------------+ 0x200 (512)
| WorkerTable (2048B = 128 × 16B，冷路径专用，热路径永不访问)          |
|   entries[MaxWorkers]: { Token atomic.Uint64, PID int64 }         |
|   注：若自定义 MaxWorkers != 128，DataOffset 按 128B 向上对齐计算    |
+-------------------------------------------------------------------+ 0xA00 (2560)
| Data Area (起始偏移 2560 = 20 × 128B，长度 TotalSize - DataOffset)  |
+-------------------------------------------------------------------+ TotalSize
```

> **性能隔离原则**：`WorkerTable` 位于独立区域（`0x200..0x9FF`），与 CL1（`Tail`）、CL2（`Head`）以及 `Data Area` 完全隔离。只要没有发生卡滞，正常读写的**热路径永远不触碰 `WorkerTable` 与字节范围锁**。

### 4.2 热接管校验、自动发现与 `WithForce(true)` 语义

- **校验流程（在 Byte `0` 排他锁保护下执行）**：
  1. 若 `created == true`：写 `State = Initializing`，清零 `WorkerTable` 与数据区并按模式初始化槽位 `seq`（MPMC 置 `2*i`，SPSC Overwrite 置 `0`），写完元数据与 CRC32 后 `atomic.Store(&State, StateReady)`。
  2. 若 `created == false`：校验 `Magic`、`Version`、`Endian`、`State == StateReady`、`CRC32`、`TotalSize == fileSize`、`Kind`、`Mode`、`Flags`、`MaxWorkers`、`Capacity`、`SlotCount`、`ElemSize`、`ElemAlign`、`SlotStride`、`TypeHash`。
  3. 任意校验不通过：
     - `!force`：返回 `ErrCorrupted`（Magic/CRC32/State 异常）或 `ErrLayoutMismatch`（字段布局/模式/容量/哈希冲突）。
     - `force`：按期望参数原地强制清零重建（如需改变文件大小则先 `truncate(0)` 再扩至新 `TotalSize`）并置 `State = Ready`。
  4. **完全匹配**：保留 `Head`、`Tail`、`Dropped`、`Recovered` 与全部未消费数据；若开启 `AutoRecover`，同时在 Byte `1` 执行冷重启试探锁（见 8.1），若 0 存活对端则当场完成崩溃残留修复。
  5. 登记自身 Worker 槽位并持有对应的内核字节锁（Byte `1` 共享锁 + Byte `1+workerSlot` 排他锁）；所有槽位均被存活进程占满时返回 `ErrTooManyWorkers`。
- **自动发现 Attach 模式**：
  - 提供便利入口 `AttachRing[T](opts ...RingOption) (*Ring[T], error)` 与 `AttachByteRing(opts ...RingOption) (*ByteRing, error)`（内部强制启用 `WithOpenOnly(true)`）。
  - 流程：先读取文件前 `2560B` 头（或先读 `128B` CL0 获取 `DataOffset`/`TotalSize` 再校验）→ 自动发现 `Capacity` / `Mode` / `Flags` / `MaxWorkers` / `SlotCount` / `ElemSize` / `TotalSize` → 若调用方同时显式传入了冲突的 Option（如显式 `WithMode(ModeMPMC)` 但头里是 `ModeSPSC`）仍严格返回 `ErrLayoutMismatch` → 对 `Ring[T]` 额外校验 `TypeHash[T]()` → 映射完整 `TotalSize` 区域。

---

## 五、定长泛型队列 `Ring[T]` 详细设计

### 5.1 对外 API

```go
func NewRing[T any](capacity uint64, opts ...RingOption) (*Ring[T], error)
// capacity 必须为 2 的幂且 >= 2（WithOpenOnly 时传 0 可自动发现）

func AttachRing[T any](opts ...RingOption) (*Ring[T], error)

// 1. 非阻塞核心原语
func (r *Ring[T]) TryPush(v T) error
func (r *Ring[T]) TryPop() (T, error)

// 2. 带 Context 的自适应阻塞读写（内部自动衔接在线崩溃探测恢复）
func (r *Ring[T]) Push(ctx context.Context, v T) error
func (r *Ring[T]) Pop(ctx context.Context) (T, error)

// 3. 批量读写（摊销原子操作，返回实际处理条数及非队满/队空错误）
func (r *Ring[T]) TryPushBatch(items []T) (int, error)
func (r *Ring[T]) TryPopBatch(dst []T) (int, error)

// 4. 零拷贝借用接口（值句柄零堆分配；创建后请勿值拷贝，跨函数传递请传指针）
func (r *Ring[T]) TryReserve() (WriteSlot[T], error)
func (r *Ring[T]) Reserve(ctx context.Context) (WriteSlot[T], error)
// WriteSlot[T]（24B 值句柄）:
//   func (s *WriteSlot[T]) Valid() bool
//   func (s *WriteSlot[T]) Value() *T
//   func (s *WriteSlot[T]) Commit()
//   func (s *WriteSlot[T]) Cancel()

func (r *Ring[T]) TryPeek() (ReadSlot[T], error)
func (r *Ring[T]) Peek(ctx context.Context) (ReadSlot[T], error)
// ReadSlot[T]（24B 值句柄）:
//   func (s *ReadSlot[T]) Valid() bool
//   func (s *ReadSlot[T]) Value() *T
//   func (s *ReadSlot[T]) Release()

// 5. 状态、恢复与生命周期
func (r *Ring[T]) Stats() RingStats   // Len, Cap, Head, Tail, Dropped, Recovered, ActiveWorkers, Mode, Overwrite, MaxMessageSize
func (r *Ring[T]) Recover() (int, error) // 显式触发一次死 Worker 扫描与无锁修复，返回本次修复槽位数
func (r *Ring[T]) Reset() error       // 仅重置 Head/Tail/Dropped/Recovered/本地缓存与数据区并重建槽位 seq，保留 Header 与 WorkerTable
func (r *Ring[T]) Flush() error
func (r *Ring[T]) Close() error
func (r *Ring[T]) Unlink() error
```

> **安全防护**：
> - SPSC 句柄本地维护 `reserved` / `pinned` 标志：未 `Commit`/`Cancel` 再次 `Reserve`/`TryPush` 返回 `ErrAlreadyReserved`；未 `Release` 再次 `Peek`/`TryPop` 返回 `ErrAlreadyPinned`。
> - `Commit()`、`Cancel()`、`Release()` 均幂等，且检查 `closed` 状态防止 `Close()` 后解引用已卸载内存引发 `SIGSEGV`。
> - `Reset()` **绝不调用**会清掉共享头的 `Region.Reset()`，而是保留 Header 与 `WorkerTable`、归零 `Head`/`Tail`/`Dropped`/`Recovered` 及本地缓存游标、清零数据区，并按模式重建槽位初始 `seq`。

### 5.2 三种并发引擎细节与正确性证明

1. **SPSC 普通模式（Wait-Free + 本地游标缓存，`ring_spsc.go`）**：
   - 数据区布局：`[capacity]T`（无每槽额外序号与 `owner`，**热路径零改动，原本即 100% 崩溃安全**）。
   - 句柄本地缓存 `cachedHead`（生产侧）和 `cachedTail`（消费侧），仅当缓存判断队满/队空时才执行对端 `atomic.Load`，大幅降低跨核 MESI 缓存行同步开销。
   - `TryPushBatch` / `TryPopBatch` 至多 2 次连续 `copy` + **1 次**原子 `Store` 发布。
   - `TryReserve` 暂不推进 `tail`，`Commit()` 时推进，`Cancel()` 为 O(1) 空操作；`TryPeek` 暂不推进 `head`，`Release()` 时推进。

2. **SPSC Overwrite 模式（62 位单调状态机 + `owner` 令牌，`ring_spsc.go`）**：
   - **槽位结构**：`{ seq atomic.Uint64, owner atomic.Uint64, value T }`（`owner` 与 `seq` 处于同一缓存行）。
   - **槽位编码**：`seq = pos*4 + state`（62 位单调序号免疫 ABA），四种状态：`stateFree = 0`、`stateReady = 1`、`stateReading = 2`、`stateEvicting = 3`。
   - **`owner` 令牌写入**：写/读抢占成功后执行 1 次本地独占缓存行 `slot.owner.Store(myToken)`（`myToken = (epoch << 8) | slotIdx`，~1–2ns，0 额外 CAS）；释放前 `slot.owner.Store(0)`。
   - **消费端释放顺序（保证 `tail - head <= cap` 强不变式）**：
     1. 读 `h = head.Load()`，尝试 `slot[h & mask].seq.CompareAndSwap(h*4 + Ready, h*4 + Reading)`，成功后写 `owner = myToken`。
     2. 拷贝数据（或零拷贝交由 `ReadSlot[T]` 持有）。
     3. 释放时必须**先** `head.CompareAndSwap(h, h+1)`，再清 `owner = 0` 并 `slot.seq.Store((h+cap)*4 + Free)`。
   - **生产端覆写流程**：
     - 未满（`tail - h < cap`）：写值 → `slot.seq.Store(tail*4 + Ready)` → `tail.Store(tail + 1)`。
     - 已满（`tail == h + cap`）：尝试 `slot.seq.CompareAndSwap(h*4 + Ready, h*4 + Evicting)`，成功后写 `owner = myToken` → `head.CompareAndSwap(h, h+1)`、`dropped.Add(1)` → 安全写新值 → 清 `owner = 0` → `slot.seq.Store(tail*4 + Ready)` → `tail.Store(tail + 1)`。
     - 抢占失败：短自旋等待普通 `TryPop` 释放；持续卡滞达到 `CheckThreshold` 时触发死 Worker 探活恢复（见 8.1）；确认对端仍存活时 `TryPush` 返回 `ErrSlotPinned`（`Push(ctx)` 退避等待 `Release`）。

3. **MPMC 模式（2x 步进改进版 Vyukov + `owner` 令牌，`ring_mpmc.go`）**：
   - 每槽结构：`{ seq atomic.Uint64, owner atomic.Uint64, value T }`（可选 `WithPaddedSlots(true)` 按 128B 缓存行对齐）；初始 `slot[i].seq = 2*i`（`cap >= 2` 且为 2 的幂）：
     - `seq == 2*pos`：空闲可写
     - `seq == 2*pos + 1`：已提交有效数据
     - `seq == 2*pos + 2`：跳过槽位（生产者 `Reserve` 后 `Cancel()` 或**崩溃自动恢复跳过**，因 `cap >= 2`，下一轮同槽位 `2*(pos+cap) >= 2*pos + 4` 永不冲突）
   - **所有权记录**：生产者 CAS 抢占 `tail` 或消费者 CAS 抢占 `head` 成功后，执行 1 次本地独占缓存行 `slot.owner.Store(myToken)`（与 `seq` 同行，~1–2ns，0 额外 CAS）；发布/归还前清零 `owner`。
   - **单 CAS 批量预留**：`TryPushBatch` 预先扫描最多 `k` 个连续空闲槽位后执行**一次** `tail.CompareAndSwap(t, t+k)` 独占整批槽位，再逐个写入并发布 `seq`；`TryPopBatch` 对称处理。

---

## 六、字节消息队列 `ByteRing` 详细设计

### 6.1 统一容量语义与公开 API

`NewByteRing(bufferBytes uint64, opts ...RingOption)` 的第一参数**始终表示数据区总字节容量**，切换 `WithMode(ModeSPSC)` / `WithMode(ModeMPSC)` / `WithMode(ModeMPMC)` 仅需改一个 Option，其余调用代码完全一致：

| 模式 | 底层布局 | 单条消息上限 `MaxMessageSize()` |
|---|---|---|
| `ModeSPSC`（默认，无 Overwrite） | 真变长 8B 对齐帧环形缓冲 | `cap/2 - 8`（`cap` 为 2 的幂，≥ 64） |
| `ModeSPSC` + `WithOverwrite(true)` | 固定槽位 62 位单调状态机 + `owner` | `WithMaxMessageSize`（默认 `4096`），槽位数由 `bufferBytes / maxMsgSize` 折算或 `WithSlotCount` 显式覆盖 |
| `ModeMPSC` | Aeron 风格 16B 对齐变长帧（含 `ownerToken`） | `cap/2 - 16`（`cap` 为 2 的幂，≥ 128；28 位 `frameSize` 上限 256MB-16B） |
| `ModeMPMC` | 运行时定长最大槽位 2x Vyukov + `owner` | `WithMaxMessageSize`（默认 `4096`），槽位数由 `bufferBytes / maxMsgSize` 折算或 `WithSlotCount` 显式覆盖 |

```go
func NewByteRing(bufferBytes uint64, opts ...RingOption) (*ByteRing, error)
func AttachByteRing(opts ...RingOption) (*ByteRing, error)

// 写接口（支持 0 字节空消息 []byte{}；超过 MaxMessageSize 返回 ErrMessageTooLarge）
func (b *ByteRing) TryPush(msg []byte) error
func (b *ByteRing) Push(ctx context.Context, msg []byte) error
func (b *ByteRing) TryPushBatch(msgs [][]byte) (int, error)

// 读接口（dst 不足时返回 ErrBufferTooSmall 且不消耗消息）
func (b *ByteRing) TryPop(dst []byte) ([]byte, error)
func (b *ByteRing) Pop(ctx context.Context, dst []byte) ([]byte, error)
func (b *ByteRing) TryPopAlloc() ([]byte, error)
func (b *ByteRing) PopAlloc(ctx context.Context) ([]byte, error)
func (b *ByteRing) TryPopBatch(maxCount int) ([][]byte, error)
func (b *ByteRing) TryConsumeBatch(maxCount int, fn func(msg []byte) bool) (int, error) // 零堆分配批量回调

// 零拷贝借用（单条消息保证内存完全连续；size < 0 返回 ErrInvalidSize；值句柄零堆分配）
func (b *ByteRing) TryReserve(size int) (WriteReservation, error)
func (b *ByteRing) Reserve(ctx context.Context, size int) (WriteReservation, error)
// WriteReservation（40B 值句柄，创建后请勿值拷贝，跨函数请传指针）:
//   func (w *WriteReservation) Valid() bool
//   func (w *WriteReservation) Bytes() []byte
//   func (w *WriteReservation) Commit() error
//   func (w *WriteReservation) CommitLen(n int) error
//   func (w *WriteReservation) Cancel()

func (b *ByteRing) TryPeek() (ReadView, error)
func (b *ByteRing) Peek(ctx context.Context) (ReadView, error)
// ReadView（40B 值句柄，创建后请勿值拷贝，跨函数请传指针）:
//   func (r *ReadView) Valid() bool
//   func (r *ReadView) Bytes() []byte
//   func (r *ReadView) Release()

func (b *ByteRing) MaxMessageSize() int
func (b *ByteRing) Stats() RingStats
func (b *ByteRing) Recover() (int, error)
func (b *ByteRing) Reset() error
func (b *ByteRing) Flush() error
func (b *ByteRing) Close() error
func (b *ByteRing) Unlink() error
```

### 6.2 各模式关键算法细节

1. **`ModeSPSC` 普通模式（`bytering_spsc.go`）**：
   - 8 字节帧头 `uint64`：低 32 位 `payloadLen`，高 32 位状态/类型（`FrameWriting` / `FrameReady` / `FramePadding`）。因严格由 `Tail.Store`/`Tail.Load` 与 `Head.Store`/`Head.Load` 的 acquire-release 关系定序，帧头读写与载荷一样使用普通非原子访存以消除冗余内存屏障；零拷贝切片采用三下标边界 `dataBuf[start:end:end]`（`cap == len`）。
   - 所有帧按 8 字节对齐：`frameSize = align8(8 + payloadLen)`。
   - 单消息上限约束为 `cap/2 - 8`：严格保证任意游标下均满足“尾部直接放得下”或“尾部 `rem` + 头部 `frameSize` ≤ `cap`”，在单次逻辑中即可写入 `FramePadding` 跳帧并回绕至 offset `0`，**杜绝空队列回绕误报 `ErrFull` 与孤儿 Padding 帧**，且每条消息 100% 连续。
   - 消费端遇到 `FramePadding` 自动跳过；`TryConsumeBatch` 批量推进本地 `h` 并按 `cap/2` 阈值或批次末尾合并 `Head.Store`；`TryPop(dst)` 若 `len(dst) < payloadLen` 直接返回 `ErrBufferTooSmall` 且不推进 `head`。

2. **`ModeSPSC` + `WithOverwrite(true)`（`bytering_spsc.go`）**：
   - 为避免变长帧头回绕复写时与旧消费端 CAS 产生帧头/载荷混合竞态及 ABA，**自动切换为固定槽位引擎**：每槽头 `{ seq atomic.Uint64, owner atomic.Uint64, length uint32, flags uint32, payload [slotSize]byte }`，复用与 `Ring[T]` SPSC Overwrite 相同的 62 位单调状态机与 `owner` 令牌，100% 免疫 ABA 并通过 `-race`。

3. **`ModeMPSC`（Aeron 风格 16B 对齐变长帧 + `ownerToken`，`bytering_mpsc.go`）**：
   - **16 字节帧头精确布局**：
     - `Word0 atomic.Uint64`：低 32 位 `payloadLen` | 中 4 位 `state`（`0=Free`、`1=FrameWriting`、`2=FrameReady`、`3=FramePadding`、`4=FrameSkipped`）| 高 28 位 `frameSize`（实际预留跨度，含头与 16B 对齐填充）。
     - `Word1 atomic.Uint64`：`ownerToken`（`(epoch << 8) | slotIdx`）。
   - **严格写入顺序（支持中途 `SIGKILL` 无损跳过恢复）**：
     1. 单次 `tail.CompareAndSwap` 预留 `frameSize`（若需回绕则在同一次 CAS 中跨过尾部 `rem` 空间并在尾部写 `FramePadding`）。
     2. `Word1.Store(myToken)`。
     3. `Word0.Store(pack(FrameWriting, frameSize, 0))`。
     4. 拷贝载荷（或交由 `WriteReservation` 零拷贝填充）。
     5. `Word0.Store(pack(FrameReady, frameSize, actualPayloadLen))`（兼容 `CommitLen(n)`）。
   - **消费端与恢复**：
     - 遇 `FramePadding` 跳过尾部；遇 `FrameSkipped`（由 `Cancel()` 或崩溃恢复标记）按 `frameSize` 清零推进，**不丢后续正常生产者的消息**。
     - 正常读/释放完成后先对整段 `frameSize` 区域执行 `clear()` 归零再推进 `head`，杜绝跨轮回绕残留字节引发误判与 `-race` 报错。

4. **`ModeMPMC`（运行时定长最大槽位 2x Vyukov + `ownerToken`，`bytering_mpmc.go`）**：
   - 固定槽位布局 `{ seq atomic.Uint64, owner atomic.Uint64, length uint32, flags uint32, payload [slotSize]byte }`，复刻 2x 步进 Vyukov 无锁算法，支持多生产/多消费完全并行、安全 `Cancel()`、单 CAS 批量、零拷贝与在线死 Worker 恢复。

---

## 七、自适应退避策略（`backoff.go`）与错误码清单（`errors.go`）

### 7.1 三阶段自适应退避

用于所有带 `context.Context` 的阻塞方法（`Push` / `Pop` / `Reserve` / `Peek`），对非阻塞热路径零开销：

```go
type BackoffConfig struct {
	SpinCount  int           // 默认 32：纯自旋重试（亚微秒 IPC 突发）
	YieldCount int           // 默认 16：调用 runtime.Gosched()
	MinSleep   time.Duration // 默认 50µs：初始休眠时间
	MaxSleep   time.Duration // 默认 1ms：最大指数退避上限
}
```

休眠阶段复用单个 `time.Timer`（及时 `Stop()` 防泄漏）并通过 `select { case <-ctx.Done(): return ctx.Err(); case <-timer.C: }` 确保取消与超时立即响应。

### 7.2 17 个 Sentinel Errors（`errors.go`）

| 错误变量 | 触发语义 |
|---|---|
| `ErrInvalidType` | `Object[T]` / `Ring[T]` 类型包含指针/引用类型等非 POD 字段，或为空/零尺寸类型 |
| `ErrInvalidSize` | 尺寸为 0 或负值、容量非 2 的幂或过小、32 位溢出、参数组合冲突、既有文件大小不匹配（`!force`） |
| `ErrSystemCall` | 底层 OS 系统调用失败（`open`、`fstat`、`ftruncate`、`mmap`、`msync`、`munmap`、`LockFileEx`、`fcntl` 等） |
| `ErrClosed` | 对已 `Close()` 的 `Region` / `Object[T]` / `Ring[T]` / `ByteRing` 执行读写、Flush、Reset 或 Recover |
| `ErrReadOnly` | 对 `WithReadOnly(true)` 映射执行写操作、`Reset()` 或 `Flush()` |
| `ErrAlreadyExists` | 使用 `WithCreateOnly(true)` 但目标共享内存文件已存在 |
| `ErrNotFound` | 使用 `WithOpenOnly(true)` 或 `Attach*` 但目标共享内存文件不存在 |
| `ErrCorrupted` | 共享队列 Header 魔数、版本、字节序、`State` 或 CRC32 校验失败 |
| `ErrLayoutMismatch` | 队列 `Kind`、`Mode`、`Flags`、`MaxWorkers`、`Capacity`、`SlotCount`、`ElemSize`、`ElemAlign`、`SlotStride` 或 `TypeHash` 不匹配 |
| `ErrFull` | 非阻塞写（`TryPush` / `TryReserve`）时队列已满 |
| `ErrEmpty` | 非阻塞读（`TryPop` / `TryPeek`）时队列为空 |
| `ErrSlotPinned` | SPSC Overwrite 模式下待淘汰槽位正被存活的消费端零拷贝 `Peek` 钉住 |
| `ErrMessageTooLarge` | `ByteRing` 写入或预留长度超过 `MaxMessageSize()` |
| `ErrBufferTooSmall` | `ByteRing.TryPop(dst)` / `Pop(ctx, dst)` 传入的 `dst` 长度小于消息长度（消息未被消耗） |
| `ErrAlreadyReserved` | SPSC 句柄在未调用 `Commit`/`Cancel` 前重复调用 `Reserve`/`TryPush` |
| `ErrAlreadyPinned` | SPSC 句柄在未调用 `Release` 前重复调用 `Peek`/`TryPop` |
| `ErrTooManyWorkers` | 并发挂载的活跃句柄已占满全部 `MaxWorkers` 个内核字节范围活体锁槽位 |

---

## 八、跨容器/跨进程崩溃自动恢复、三平台适配与无锁高性能保障

### 8.1 跨容器/跨进程崩溃自动恢复机制（`ring_recovery.go`）

#### 为什么不能用 PID + 租约心跳判活？
- **容器 PID 命名空间冲突与 PID 复用**：不同容器内的进程均可拥有 `PID=1`，且 `kill(pid, 0)` 在跨容器下完全失效；进程崩溃后 PID 可能被无关新进程瞬间复用。
- **租约心跳的固有缺陷**：需要每个句柄常驻后台心跳协程，既消耗资源，又会在 Go GC STW 或 K8s CPU Throttling 时造成**活进程被误判死亡（脑裂破坏数据）**。

#### 核心方案：内核字节范围活体锁（零心跳协程、0ms 感知、零误判）
- 每个活跃句柄在共享文件对应偏移 `1 + workerSlot`（Bytes `2 .. 1+MaxWorkers`）上持有内核排他字节锁，并在 `WorkerTable[workerSlot]` 中记录唯一递增的 `Token = (epoch << 8) | slotIdx`。
- 进程无论因 `SIGKILL`、OOM Killer、`panic` 退出还是 Windows `TerminateProcess` 死亡，**OS 内核在回收进程句柄表的瞬间（0ms）自动释放其全部字节范围锁**，跨容器（共享 `/dev/shm` 或 `emptyDir(medium: Memory)`）同样由同一宿主机内核裁决。
- 对端判活只需在**冷路径**执行一次非阻塞试探锁：抢到即 100% 证明原持有者已死（0% GC/CPU-throttle 误判，同时立即释放试探锁）。

#### 两条自动恢复路径

1. **冷重启自动恢复（0ms 证明、100% 保留未消费消息）**：
   - 新句柄启动挂载时（Byte `0` 锁内），若非阻塞获取 Byte `1`（全局活体锁）的排他锁成功，即可**数学证明此刻没有任何存活对端进程**。
   - 立即扫描全部槽位/帧：清理所有悬空的 `owner`、未完成的 `FrameWriting` / `Reading` / `Evicting` / `seq` 预留槽，并累加 `Recovered`。**所有已提交、未消费的有效消息 100% 无损保留**。

2. **在线热恢复（零阻塞、零中断、无锁 CAS）**：
   - 正常运行时完全零开销；仅当某读写端在同一 `pos`/偏移连续卡滞达到 `CheckThreshold`（默认 `64` 次）或调用方显式调用 `Recover()` 时，才进入冷路径检查 `ownerToken` 对应内核锁：

   | 队列与模式 | 典型崩溃卡滞状态 | 在线无锁自动恢复动作 |
   |---|---|---|
   | **`Ring[T]` / `ByteRing` `ModeSPSC`（普通）** | 任意点崩溃 | **天然崩溃免疫**：未提交 `Tail` 不可见，重启覆写；未推进 `Head` 消息 At-Least-Once 重放 |
   | **`Ring[T]` / `ByteRing` `ModeMPMC`** | 生产者卡在 `seq == 2*pos`；消费者卡在 `seq == 2*pos+1` | 确认 `owner` 已死 → 生产者死：无锁 `CAS(2*pos, 2*pos+2)` 标记跳过槽位；消费者死：无锁 `CAS(2*pos+1, 2*(pos+cap))` 归还空闲槽位；`Recovered++` |
   | **`Ring[T]` / `ByteRing` `ModeSPSC + Overwrite`** | 卡在 `Reading` 或 `Evicting` | 确认对端已死 → 无锁 `head.CAS(h, h+1)` + `slot.seq.CAS` 释放并清 `owner`；`Recovered++` |
   | **`ByteRing` `ModeMPSC`** | 卡在 `FrameWriting` | 读 `Word0` 的 `frameSize` 与 `Word1` 的 `ownerToken` → 确认已死 → 无锁 CAS 标为 `FrameSkipped`、清零推进，`Recovered++`，**完全不丢后续正常消息** |

   - **2ns 极限窗口兜底**：存在极窄理论窗口——进程在 CAS 抢占游标后、写入 `ownerToken` 指令（~1–2ns）前被 `SIGKILL`，此时槽位 `owner == 0`。仅当**同时满足**以下两个条件时才触发兜底：
     1. 同一 `pos`/偏移连续卡滞超过 `StallTimeout`（默认 `5s`）；
     2. 扫描 `WorkerTable` 发现**至少存在一个经内核字节锁证实已死的活跃注册 worker**。
     - 满足时：MPMC 执行跳过/归还 CAS；MPSC 在确认无后续活跃帧后安全推进/重置游标。**绝不误伤存活但慢速的零拷贝 `Peek`/`Reserve` 持有者。**

#### 各模式崩溃行为总览

| 场景 / 模式 | 跨进程用法 | `SIGKILL` / OOM / `TerminateProcess` 后结果 |
|---|---|---|
| **初始化写 Header** | 任意 | OS 自动释放 Byte `0` 锁；后来者见 `State != Ready` 自动安全重建 |
| **`ModeSPSC`（普通）** | 1 生产 + 1 消费 | 原本即 100% 免疫，零丢失/重启自动接续 |
| **`ModeSPSC`（Overwrite）** | 1 生产 + 1 消费 | **自动恢复**：冷重启或在线检测对端已死后无锁释放被钉槽位，不再永久卡死 |
| **`ByteRing` `ModeMPSC`** | N 生产 + 1 消费 | **自动恢复**：悬空帧按 `frameSize` 标 `FrameSkipped` 跳过，不阻塞后续正常生产者 |
| **`ModeMPMC`** | N 生产 × 多协程 + M 消费 × 多协程 | **自动恢复**：死生产者槽位标 `2*pos+2` 跳过，死消费者槽位归还 `2*(pos+cap)`，业务零停滞 |

---

### 8.2 Windows / macOS / Linux 三平台完整适配矩阵

| 维度 | Linux (`//go:build linux`) | macOS (`//go:build darwin`) | Windows (`//go:build windows`) | FreeBSD (`//go:build freebsd`) |
|---|---|---|---|---|
| **默认映射路径** | `/dev/shm`（不可写/不存在自动降级 `os.TempDir()`） | `os.TempDir()` | `os.TempDir()` | `os.TempDir()` |
| **共享内存映射 API** | `unix.Mmap(MAP_SHARED)` / `unix.Munmap` | `unix.Mmap(MAP_SHARED)` / `unix.Munmap` | `CreateFileMapping`（64 位 `maxSizeHigh/Low`）+ `MapViewOfFile` / `UnmapViewOfFile` | `unix.Mmap(MAP_SHARED)` / `unix.Munmap` |
| **空间预分配** | `unix.Fallocate(fd, 0, 0, size)`（默认开启，不支持 FS 自动降级，防 64MB tmpfs 延迟 `SIGBUS`） | `unix.Ftruncate`（空操作 `preallocate`） | `SetFilePointerEx` + `SetEndOfFile`（支持精确 64 位尺寸与 `force` 截断清零） | `unix.Ftruncate`（空操作 `preallocate`） |
| **字节范围锁 & 活体锁** | `F_OFD_SETLK` / `F_OFD_GETLK`（天然句柄级隔离）；旧内核/seccomp 自动降级 POSIX `F_SETLK` | `inodeLockTable`（按 `(dev, ino)` 引用计数 + `localWorkers` 128-bit 位图）+ POSIX `F_SETLK` / `F_GETLK` | 原生句柄级 `LockFileEx` / `UnlockFileEx`（非阻塞 `LOCKFILE_FAIL_IMMEDIATELY` 判活） | 同 macOS（`lock_other_unix.go`） |
| **防句柄泄漏 / 权限** | `O_CLOEXEC` + 默认 `0600` + 显式 `WithPerm` 补 `Fchmod` | `O_CLOEXEC` + 默认 `0600` + 显式 `WithPerm` 补 `Fchmod` | `UTF16PtrFromString` + `FILE_SHARE_DELETE` + 保留 `fp` 至 `Close()` | `O_CLOEXEC` + 默认 `0600` + 显式 `WithPerm` 补 `Fchmod` |
| **显式刷盘持久化** | `unix.Msync(data, unix.MS_SYNC)` | `unix.Msync(data, unix.MS_SYNC)` | `FlushViewOfFile` + `FlushFileBuffers(fp)` | `unix.Msync(data, unix.MS_SYNC)` |
| **`go vet` 指针安全** | `unsafe.Slice` 零警告 | `unsafe.Slice` 零警告 | `unsafe.Slice((*byte)(unsafe.Add(nil, addr)), size)` 零警告 | `unsafe.Slice` 零警告 |
| **`Unlink` 行为** | 立即删目录项，旧映射持续有效 | 立即删目录项，旧映射持续有效 | 已带 `FILE_SHARE_DELETE`；需全员 `Close()` 后才可同名重建 | 立即删目录项，旧映射持续有效 |
| **缓存行对齐** | 128B（覆盖 x86_64 64B 与相邻行预取、ARM64） | 128B（原生匹配 Apple Silicon M 系列 128B 缓存行） | 128B（覆盖 x86_64 & Windows ARM64） | 128B |

> **为什么 macOS / FreeBSD 需要 `inodeLockTable`？** POSIX `fcntl(F_SETLK)` 锁绑定在**进程级**而非句柄级：同进程打开两个指向同一文件的句柄时，A 与 B 的锁互不冲突，且关闭任意一个 `fd` 会一次性释放该进程在该 inode 上的**全部**锁！`lock_other_unix.go` 通过进程内按 `(dev, ino)` 维护引用计数与 128-bit `localWorkers` 位图，仅在引用计数归零时关闭底层/释放对应字节范围，彻底抹平 macOS/FreeBSD 与 Linux `F_OFD_SETLK`、Windows `LockFileEx` 的语义差异。

---

### 8.3 无锁与极致高性能架构保障

为确保所有队列真正做到无锁（Lock-Free / Wait-Free）并压榨硬件极限吞吐与亚微秒延迟，采用 9 项核心工程设计：

1. **128B 缓存行严格隔离**：Metadata（CL0）、Producer 热行（CL1：`Tail`/`Dropped`）、Consumer 热行（CL2：`Head`/`Recovered`）、Worker 分配行（CL3）各自独占 128B 缓存行，彻底消除跨核 False Sharing。
2. **热冷路径彻底分离**：`WorkerTable` 独立位于 `0x200..0x9FF`；内核字节范围锁仅在启动、关闭及卡滞超过 `CheckThreshold` 时触碰；**正常读写热路径 0 系统调用、0 文件锁、0 互斥锁、0 堆分配**。
3. **SPSC 本地游标缓存**：生产侧缓存 `cachedHead`、消费侧缓存 `cachedTail`，仅在队列看似满/空时才执行对端跨核 `atomic.Load`，大幅降低 MESI/MOESI 总线流量。
4. **2 的幂容量与位掩码寻址**：全部槽位/字节缓冲容量强制 2 的幂，以 `idx & mask` 替代昂贵的取模除法指令。
5. **批量读写原子摊销**：SPSC 批量至多 2 次连续 `copy` + **1 次**原子 `Store`；MPMC 批量预扫描后 **1 次** `CAS(pos, pos+k)` 独占整批槽位，将跨核原子开销摊销至 `1/N`。
6. **零拷贝借用接口**：`Reserve`/`Commit`、`Peek`/`Release` 以及 `ByteRing.TryConsumeBatch` 直接暴露共享内存连续切片/指针，消除大结构体与大报文二次拷贝及 GC 压力。
7. **可选 128B 槽位对齐（`WithPaddedSlots(true)`）**：MPMC 多核高频争用场景下避免相邻槽位落在同一缓存行导致的伪共享乒乓。
8. **`unsafe.Add` 无边界检查索引**：初始化校验后通过 `unsafe.Add(basePtr, idx*slotStride)` 寻址，配合 `slot.owner` 与 `slot.seq` 同缓存行布局，确保单次所有权标记仅花费 ~1–2ns（0 额外 CAS）。
9. **零后台心跳协程**：无定时器、无 goroutine 泄漏、无 GC STW 干扰，库自身常驻 CPU 开销为 **0%**。

#### 各队列热路径开销矩阵（正常非卡滞路径）

| 队列与模式 | 并发级别 | 热路径原子操作（单条） | 系统调用 | 堆分配 | 互斥锁 |
|---|---|---|---|---|---|
| `Ring[T]` `ModeSPSC`（普通） | **Wait-Free** | 1 Load（命中缓存 0 跨核）+ 1 Store | **0** | **0** | **0** |
| `Ring[T]` `ModeSPSC`（Overwrite） | Lock-Free | 1 CAS（仅队满/读时）+ 1–2 独占 Store | **0** | **0** | **0** |
| `Ring[T]` `ModeMPMC` | **Lock-Free** | 1 Load + 1 CAS + 2 独占 Store（`owner`/`seq`） | **0** | **0** | **0** |
| `ByteRing` `ModeSPSC`（普通） | **Wait-Free** | 1 Load（命中缓存 0 跨核）+ 1–2 Store | **0** | **0**（`TryPop(dst)` / `Peek`） | **0** |
| `ByteRing` `ModeSPSC`（Overwrite） | Lock-Free | 1 CAS（仅队满/读时）+ 1–2 独占 Store | **0** | **0** | **0** |
| `ByteRing` `ModeMPSC` | **Lock-Free** | 1 Load + 1 CAS（含跳帧）+ 2 独占 Store | **0** | **0** | **0** |
| `ByteRing` `ModeMPMC` | **Lock-Free** | 1 Load + 1 CAS + 2 独占 Store | **0** | **0** | **0** |

---

### 8.4 跨进程运维约束清单

1. **跨 OS 用户共享权限**：Unix 默认 `0600` 防非授权用户破坏原子游标；跨用户/同组协作时显式传 `WithPerm(0660)`（实现自动补 `unix.Fchmod` 避开 `umask 0022` 降权）。
2. **Docker / K8s `/dev/shm` 容量陷阱**：容器默认 `/dev/shm` 仅 `64MB`，Linux `tmpfs` 上稀疏 `ftruncate` 会假成功并在运行时写满时触发无法 `recover` 的 `SIGBUS`。默认开启 `WithPreallocate(true)`（`unix.Fallocate`）使空间不足在启动期直接报 `ENOSPC`。
3. **容器隔离**：不同容器共享 `/dev/shm` 需共享 IPC 命名空间（`--ipc=container:...`）或通过 `WithFinder` 指向共享的 `emptyDir(medium: Memory)` 卷。
4. **跨独立二进制与跨语言**：同构 Go 结构体（即便在不同 package）`TypeHash` 相同可直接互通；若涉及**跨语言（C++/Rust）或 32/64 位混部**，推荐使用 `ByteRing`（固定位宽 Header + `EndianCheck` 魔数）。
5. **热期禁止 `WithForce(true)` 缩容**：仍有进程映射旧尺寸时强行缩容截断文件会在 Unix 上导致对端触发 `SIGBUS`；`WithForce` 仅用于冷启动或排空恢复。
6. **避免过早 `Unlink` 脑裂**：先 `Unlink` 会删除目录项，存量进程继续操作旧 inode，而新启动进程会新建同名不同 inode 的独立队列造成脑裂。`Unlink` 应由生命周期管理方在全部相关进程退出后执行。
7. **Windows `Unlink` 行为**：虽然开启了 `FILE_SHARE_DELETE`，Windows 上仍须等所有进程均执行 `Close()` 后才允许以**同名**重新创建。

---

## 九、分阶段实施与验证计划

确认进入编码阶段后，按以下 5 步实施与验收：

1. **工程配置、底层挂载与跨平台字节锁重构**：修正 `go.mod`（`module github.com/eslizn/shm`、移除 `github.com/pkg/errors`），实现 `errors.go`、`options.go`、`pod.go`、`region.go`、`region_unix.go`、`region_linux.go`、`region_other_unix.go`、`region_windows.go`、`lock_linux.go`、`lock_other_unix.go`、`lock_windows.go`、`object.go`。
2. **队列公共支撑层与崩溃自动恢复引擎**：实现 `backoff.go`、`ring_header.go`（2560B 缓存行对齐头、`WorkerTable`、CRC32、`Attach*` 自动发现与热接管校验）、`ring_recovery.go`（Worker 槽注册/注销、内核活体探活、冷重启修复、在线无锁 CAS 恢复与 2ns 极限窗口兜底）。
3. **定长泛型无锁队列 `Ring[T]`**：实现 `ring.go`、`ring_spsc.go`（普通 + 62 位 Overwrite + `owner`）、`ring_mpmc.go`（2x 步进 Vyukov + 安全 `Cancel()` + 单 CAS 批量 + `owner`）。
4. **字节消息无锁队列 `ByteRing`**：实现 `bytering.go`、`bytering_spsc.go`（8B 对齐变长帧 + Overwrite 固定槽位）、`bytering_mpsc.go`（16B 对齐 Aeron 变长帧 + `ownerToken` + `FrameSkipped` + `clear()`）、`bytering_mpmc.go`（运行时定长槽位 2x Vyukov + `owner`）。
5. **全量验证与文档更新**：
   - 单元测试与 `-race` 高并发压测：`go test -v -race -count=1 ./...`（覆盖边界条件、Overwrite 竞态、`Reserve`/`Cancel`、`Peek`/`Release`、`CommitLen`、`ErrBufferTooSmall`、`ErrTooManyWorkers`、0 字节消息、热接管与 `TypeHash` 拦截、macOS `inodeLockTable` 同进程多句柄隔离、测试后无 `/dev/shm` 残留）。
   - 真实跨进程 IPC 测试：通过 `exec.Command(os.Args[0], "-test.run=...")` 启动独立生产/消费子进程验证 `Object[T]`、`Ring[T]`（SPSC/MPMC）与 `ByteRing`（SPSC/MPSC/MPMC）跨进程通信、并发首次创建及重启热接管。
   - **真实进程崩溃自动恢复测试**：启动子进程在持有 `Reserve`/`Peek`/`Reading`/`Evicting`/`FrameWriting` 槽位时发送 `SIGKILL`（Windows 使用 `Process.Kill`/`TerminateProcess`），验证：① **在线热恢复**（存活对端自动无锁跳过/归还并继续正常收发后续消息）；② **冷重启修复**（全员退出后新进程经 Byte `1` 锁判定 0 存活对端并保留 100% 已提交未消费消息）。
   - 跨平台静态检查与编译验证：`linux/amd64`、`darwin/amd64`、`darwin/arm64`、`windows/amd64`、`windows/arm64`、`freebsd/amd64` 全平台 `go vet ./...` 与 `go build ./...` 零错误零警告。
   - 性能基准测试（验证热路径 0 allocs/op，输出单条/批量/零拷贝吞吐与延迟对比）并同步更新 `README.md` 与 `Makefile`。

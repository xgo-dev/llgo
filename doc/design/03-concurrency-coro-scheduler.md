# Proposal 03: Pluggable Concurrency (`stackless`/`stackful`/`pthread`) & Unified `G/M/P` Runtime

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md)  
> **Pipeline Stage**: Stage 5 (`internal/coro`) + Go-First Scheduler (`internal/runtime/overlay`)

---

## 1. Design Goals

1. **Compile-time pluggable execution models** (`stackless` default, `stackful`, `pthread`) with **zero runtime virtual-dispatch overhead** on the hot path.
2. **Preserve every battle-tested scheduling & coroutine safeguard** — `cframe` small-frame arenas, post-suspend stack preservation, Go 1.23+ `iter.Pull` (`runtime.newcoro`/`coroswitch`), multi-core work-stealing `G/M/P`, 3-layer preemption, anti-blocking dual-mode I/O + lazy `Detach-M` + `sysmon` retake, strict anti-thread-pool-explosion caps, bounded spinning, tail-latency fairness, sharded 4-ary timer wheels, compact pooled `select`, and `0 Hz` idle signal wait — implemented cleanly in **Go-first runtime code** unified across Native, Wasm, and Embedded.

---

## 2. Compile-Time Pluggable Concurrency Model (Zero Performance Penalty)

### 2.1 Static Polymorphism Contract
The concurrency strategy is fixed at compile time (`-coro=stackless|stackful|pthread` or target default) and selects internal runtime build tags (`llgo.coro.stackless` / `llgo.coro.stackful` / `llgo.coro.pthread`). Six low-level primitives (`spawnG`, `parkCurrentG`, `readyG`, `yieldCurrentG`, `currentG`, `scanGRoots`) are concrete functions that inline directly into `chan`, `select`, `sync`, `netpoll`, `iter.Pull`, and `timer`.

| Execution Model | Stage 5 (`internal/coro`) | Runtime Mechanics | Best Use Case |
|---|---|---|---|
| **`stackless`** *(Default Native & Wasm)* | Full `goir` coroutine lowering (converged 2-symbol ABI: single public Go entry `pkg.F` + package-private `pkg.F$resume`); lazy frame allocation (0 alloc & 0 coroutine-dispatch entry check when non-suspending) | Executes directly on `M`'s native OS stack; zero per-G `mmap` stacks; zero context-switch asm; target-sized uniform frame header (16B on 32-bit, 24B on 64-bit) + Per-G `cframe` arena | Production servers, high-fanout concurrency (millions of Gs), Wasm (zero Asyncify), MCUs |
| **`stackful`** | Skips splitting; lowers `OpGoSpawn` to `runtime.newproc` | Pooled per-G stacks (size configurable via `-goroutine-stack-size` / target `default-stack-size`) with guard pages + tiny arch context-switch asm on the **same `G/M/P` work-stealing scheduler** | C libraries requiring deep re-entrant native stacks across yields |
| **`pthread`** | Skips splitting; lowers `OpGoSpawn` to pooled OS thread + `G` binding | 1:1 OS thread per G (stack configurable via `-goroutine-stack-size` / `-pthread-stack-size`); parks via `futex`/`ulock`/`WaitOnAddress`; optional `P` token cap for `GOMAXPROCS` | `-asan`/`-race` debugging, minimal-transform diagnostics, strict OS-thread affinity |

### 2.2 Stage 5 Coroutine Types, Shared `coro` ↔ `runtime/gc` Frame ABI & `G` Hot Prefix

Concrete Stage 5 concurrency definitions live in [internal/coro/coro.go](../../internal/coro/coro.go) (`Mode` with `NeedsSplitting()`/`UsesNativeStack()`, `SuspendSite.NeedsLoopSplit()`, `FrameSlot.HasPointers()`, `FrameLayout` with `UsesCFrame()`/`HasPointers()`/`HasLoopSuspend()`/`PtrSlots()`, standalone frozen-in / fresh-out `Lower`, and the shared-workspace `LowerInto(work, ...)` entry point invoked by `internal/dag`). Under the converged 2-symbol ABI, `SuspendSite.NeedsLoopSplit()` and `FrameLayout.HasLoopSuspend()` govern two decisions: (1) keeping `pkg.F$resume` compiled at normal hot optimization level (neither `Cold` nor `MinSize`) whenever a suspend site lies inside a loop so steady-state resumed iterations stay optimized, and (2) forbidding `-Oz` shared-body folding so `pkg.F`'s initial loop CFG remains 100% reducible.

**Shared `coro` ↔ `runtime/gc` ABI Contract** (cross-tested across ILP32, Wasm32 W32/J32, and LP64/J64 by [internal/coro/abi_test.go](../../internal/coro/abi_test.go) against [internal/runtime/gc/gc.go](../../internal/runtime/gc/gc.go)):
- Coroutine frames are Go-managed structs whose layout and GC bitmap word stride use the target's **Go pointer-storage word width** (`target.Info.WordSize == sizeof(unsafe.Pointer)`), NOT the C physical address width (`target.Info.PtrSize`):
  - **64-bit native & Wasm64 J64 (`js/wasm` + `-tags=llgo.wasm.emscripten.memory64`: `WordSize = 8, AddrSize = 8`)**: 24 bytes — `Child` GC ptr `@0`, `Resume` `@8`, `State` `@16`, `Flags` `@20`, align 8;
  - **Wasm32 W32/J32 (`wasip1/wasm`, `js/wasm` without `memory64`: `WordSize = 8, AddrSize = 4`)**: **24 bytes** — follows official Go WebAssembly's 64-bit word model (`Child @0`, `Resume @8`, `State @16`, `Flags @20`, align 8; valid Memory32 addresses use low 32 bits, high 32 bits zero);
  - **True 32-bit Go word targets (`386`, `Cortex-M`, `riscv32`: `WordSize = 4, AddrSize = 4`)**: 16 bytes — `Child` GC ptr `@0`, `Resume` `@4`, `State` `@8`, `Flags` `@12`, align 4.
- `coro.NewFrameLayout(goWordSize, physAddrSize)` initializes `PtrBitmap` with bit 0 set (`0x01`) for the `Child` pointer at word 0 (width `WordSize`), and additional GC pointer slots are packed contiguously right after the header so `[0, PtrData)` and `PtrBitmap` cover every live pointer root deterministically.
- On every exceptional exit, `internal/lower` is responsible for emitting balanced `ShadowFrame` pops (`gcPush`/`gcPop`), clearing `tls.suspFrame = nil` (so an early callee fault can never leave a stale handle for subsequent deferred calls), and emitting `in_c_since` unwind exits before Go `defer`/catch execution (verified by Phase 0 positive/negative lowering tests), while `lir.CGU.Verify()` enforces generic `BlockInvoke`/landingpad/SSA structural invariants.

At runtime, all three modes share an identical cache-line-friendly hot prefix on `runtime.g` (`gcFrame`, `suspFrame`, `m`, `deferTop`, `dstackPtr`, `cframePtr`, `noSuspendDepth`, `status`, `goid`), while mode-specific fields (`stackful` stack bounds / `pthread` handle) live conditionally at the tail via build tags so `stackless` never pays cache-line bloat.

---

## 3. Stage 5 Stackless Coroutine Lowering (`internal/coro`)

When `Mode == ModeStackless`, Stage 5 transforms post-`opt` `goir` cleanly in one forward pass (never backtracking to `internal/opt`). In the unified mid-end pipeline owned by `internal/dag`, `coro.LowerInto(work, ...)` operates in-place on Stage 4's mutable working `*goir.Package` (1 `Derive` at Stage 4 entry, lightweight Stage 4 op-dialect check between `opt.RunOn` and `coro.LowerInto`, and 1 full `work.Freeze()` at Stage 5 exit), while standalone frozen-in / fresh-out `coro.Lower` remains available for isolated unit and formal testing:

1. **Converged 2-Symbol ABI (Single Public Go Symbol `pkg.F` + Package-Private `pkg.F$resume`)**:
   - **Single Public Go Symbol `pkg.F(args...) -> R`** (used uniformly by direct calls, closures, interface dispatch, `reflect.Call`, shared stdlib, and plugins): handles **initial invocations only** — preserving the exact Go signature with **zero coroutine-dispatch entry check**, **zero argument registers stolen by `(tls, frame)`** (critical on x86-64 System V), direct CPU-register return, **0 heap allocation** when non-suspending, and **100% reducible hot loops by construction** (zero resume edges ever enter `pkg.F`, keeping LLVM `LoopRotate`, `LICM`, `SCEV`, auto-vectorization, and `RAGreedy` fully intact on calls that never suspend). Because normal return preserves the invariant `tls.suspFrame == nil`, colored call sites perform a single post-call L1 load (`tls.suspFrame != nil`) with no pre-call clear; Stage 6 hoists **at most one dominating `@runtime.tlsPtr()`** per function (or loop preheader / cold branch when only a cold branch contains a safepoint or may-suspend call) so loops and multi-call functions reuse one `%tls` register instead of invoking `_tlv_get_addr` per call site. Eliminates `F` entry trampolines, cross-package `$coro` symbol coordination, and `LowerCrossPkgCoroBridge` completely.
   - **Single Package-Private `pkg.F$resume(tls, frame, retOut) -> int32`** (never part of cross-package ABI): merges `llgo2`'s separate `F$rescoro` and `F$resume` functions into **one** internal resume state machine receiving `tls` directly (eliminating 1 trampoline call hop and 1 redundant TLS lookup per resumed frame, and cutting function/symbol count in half vs. 4-symbol loop lowering — note that because post-suspend code appears in both `pkg.F` and `pkg.F$resume`, Phase 0 A/B gates in Proposal `07` explicitly measure both stripped binary size and LLVM compile time). Drives `h.Child.ResumeFn(tls, h.Child, &retSlot)` through a single shared child-resume `invoke` landingpad — avoiding dummy-argument re-entry, `$iface` value-receiver wrapper nil-deref/data-race bugs, double-spilling of callee arguments, and `reflect.Call` FFI re-marshaling on resume.
   - **Hot vs. Cold Optimization Policy for `pkg.F$resume` (Governed by `FrameLayout.HasLoopSuspend()`)**:
     - When **`!HasLoopSuspend()`** (acyclic / straight-line suspension): `pkg.F$resume` executes at most once per suspend site and is tagged **`Cold` + `MinSize`**; under `-Oz`, small non-loop functions may optionally fold an internal shared body transparently behind the exact same public `pkg.F` ABI to eliminate post-suspend code duplication.
     - When **`HasLoopSuspend()`** (at least one suspend site lies inside a loop — e.g., `for { v := <-ch; handle(v) }`, network accept/read loops, worker pools, or resumed strip-mined loops): after the first park, all steady-state loop iterations execute inside `pkg.F$resume`, so `pkg.F$resume` MUST be compiled at **normal hot optimization level (neither `Cold` nor `MinSize`)**, preserving unrolling, LICM, and hot text placement (and keeping strip-mined inner compute loops as reducible natural loops inside `pkg.F$resume`).
2. **Full Stage 5 Semantic Ownership & Per-Site Direct Spills (Zero `.spill_*` Bloat)**:
   - Stage 5 completes GoIR-level rematerialization (C-1: recomputing pure addresses/constants/field offsets after resume), unsafe-`OpAlloc` promotion, **per-site direct live-value saving** (spilling only the exact values live across *this* suspend site on the cold suspend edge — zero eager fast-path `.spill_*` stack stores and zero wholesale frame save/restore), standard SSA reconstruction for `pkg.F$resume`, pointer-first frame layout, and per-site dead-pointer zeroing (`DeadPtrSlot`). Stage 6 performs pure physical lowering without repeating Go-level coroutine liveness analysis.
3. **Address-Taken & Self-Pointer Local Promotion Before Lazy Frame Allocation**:
   - Because frames are allocated lazily at first suspension (not eagerly at entry), Stage 5 analyzes address-taken `OpAlloc`s (including self-referential structs such as `strings.Builder` / `bytes.Buffer` and `&local` surviving across a suspend point, using full `CrossOrLoop` / `KillLoop`-aware checks) and promotes *only* unsafe cross-suspend allocas to Per-G `dstack` or heap **before** their address is taken — eliminating dangling stack pointers while keeping non-address-taken and strictly post-suspend locals (`NoEscape`, map iterators, temporary boxes) on the native OS stack.
4. **Per-G `cframe` Side-Stack Arena + GC-Heap Fallback**:
   - Eligible small non-escaping coroutine frames (`Size <= 512 B`, `PtrData <= 512 B`, `Align <= 16`) allocate/free in O(1) from a fast **Per-G `cframe` bump arena** (scanned via `g.cframeTop`, bitmap cleared on free) instead of general GC spans. Larger frames (`> 512 B`) allocate on the GC heap so concurrent GC marking never races with manual frame reclamation.
5. **Exact Interference-Graph Slot Coloring**: Uses `(*ssa.Liveness).Interference(f, isTracked)` (interface declared in [internal/ssa/live.go](../../internal/ssa/live.go); algorithm pending Phase 1) to pack all GC pointers at the front of the frame (minimizing `PtrData` and producing exact `PtrBitmap` while honoring `//go:uintptrescapes`), color non-overlapping cross-suspend spill values into shared slots, and dead-clear stale pointer slots (`DeadPtrSlot`) before suspending. Large functions with excessive cross-suspend spill sets follow the same bounded-memory fallback principle as Stage 6.4 (falling back to linear slot assignment instead of allocating quadratic interference matrices, with a spill-specific threshold tuned independently from Stage 6's 4,096 GC-root cap).
6. **Tail-Call Passthrough, `nosuspend` Sinking & Higher-Order Static Parameter Specialization**:
   - Pure tail-forwarding wrappers (`$iface` value-receiver thunks) forward directly to `pkg.F` with zero frame generation and are never re-entered on resume (`h.ResumeFn` resumes the underlying method directly);
   - `sync.Mutex.Lock` / `RWMutex` fast paths sink `nosuspend` guards into `lockSlow` so uncontended `CAS` stays 3 instructions;
   - IPA / Stage 4 supports **`MaySuspendWithStaticParams`** specialization for higher-order functions (`sort.Slice`, `slices.SortFunc`, iterators) bound to proven non-suspending callbacks so pure hot paths are never conservatively colored as coroutines.
7. **Stackless `reflect.Call` & Isolated C `//export` Blocking Callbacks**:
   - `reflect.Value.call` invokes `pkg.F` once via zero-`libffi` `runtime.reflectcall`; if `pkg.F` suspends, `reflect.Value.call$resume` drives `h.ResumeFn(tls, h, retBuf)` directly without re-marshaling arguments or pinning `M`.
   - C→Go `//export` callbacks that execute blocking Go operations isolate the C call thread safely (`noSuspendDepth++` + `entersyscall` P-detach on OS wait, or a dedicated nested waiter G + `entersyscall` + precise GC rooting of `h` if driven via a `block_on` loop) so `GOMAXPROCS=1` never deadlocks and an outer running `G` is never concurrently scheduled on another `M`.
8. **Coroutine Frame DWARF Mapping (C-2)**: Emits `DW_OP_plus_uconst` frame-base offset metadata so GDB/LLDB inspect local variables seamlessly inside suspended/resumed frames.
9. **Busy-Poll Cooperative Preemption Promotion**: Upgrades `OpPreemptCheck` inside small natural loops containing a fast-path suspend site to cooperative yield points, guaranteeing fairness under `GOMAXPROCS=1` even when inner operations do not block.

---

## 4. Unified `G/M/P` Work-Stealing Scheduler & Production Safeguards

All three concurrency modes share one Go-first `G/M/P` scheduler implementing the full suite of production safeguards:

### 4.1 Lock-Free Per-P Runqueues, Work-Stealing & Tail-Latency Fairness
- **Per-P Local Ring Buffer + L1-Hot `runnext`**: `p.runqPut` / `p.runqGet` touch zero global atomics. `activePMask` (analogous to Go's `sched.idlepMask`) updates only on `P` acquire/release transitions.
- **Half-Stealing with Ping-Pong Protection**: Idle `M`s steal half (`n - n/2`) of a victim `P`'s local ring buffer. To avoid shattering cache locality on uncontended producer-consumer ping-pong, a victim's `runnext` is stolen only when the victim `P` is idle or after a spinning threshold.
- **Bounded LIFO `runnext` Streak (Cap = 4)**: `runqGetFair` keeps L1-hot LIFO handoffs when `runq` is empty, but caps consecutive `runnext` hops at 4 whenever FIFO waiters exist in `p.runq` — preventing high-concurrency bursts from causing long p99 tail-latency starvation.
- **Global Overflow Fairness & Batching**: Every 61st local schedule polls the global overflow runqueue (preventing global starvation); overflow spills and refills move half-queue batches under a dedicated `rqMu`; `select` wakeups flush in 32-coro batches.
- **Per-P Coroutine Object Pools & Lean Context-Switch Hot Path**: L1-local `G` freelist with O(1) half-return (32 entries) to the global pool eliminates allocation and lock contention on short-lived goroutines. Per-G `dstack` and `cframe` chunks attach lazily so short-lived goroutines that never allocate a side-stack or coroutine frame pay only a single null check on step entry/exit instead of saving and restoring 8 TLS fields on every resume.

### 4.2 Three-Layer Preemption
1. **10 ms `sysmon` Preemption Quantum**: Background `sysmon` sets the global/per-P preemption flag every 10 ms (matching Go's `forcePreemptNS`).
2. **Compiler `Loop Strip-Mining`** (Stage 4): Hoists safepoint/preemption checks out of hot loops to stride boundaries while leaving proven pure-leaf inner loops check-free.
3. **Busy-Poll Loop Promotion** (Stage 5): Guarantees cooperative preemption inside tight polling loops under `GOMAXPROCS=1`.

### 4.3 Anti-Blocking (Dual-Mode I/O + Lazy `Detach-M` + `sysmon` Retake)
- **Mode 1 — Event-Driven Netpoller**: Edge-triggered `kqueue` (`EV_CLEAR` on Darwin/BSD), `epoll` (`EPOLLET` on Linux), and `IOCP` (Windows), synchronized with full `seq_cst` Dekker memory barriers (safe on ARMv8.3+ `+rcpc`) for microsecond wakeup latency and instant `pollUnblock`/`pollClose`/deadline delivery.
- **Mode 2 — Explicit `entersyscall`/`exitsyscall` `Detach-M`**: Blocking syscalls and non-pollable fds proactively hand off their `P` so runnable goroutines never stall.
- **Zero-Overhead Lazy CGo `Detach-M` + `sysmon` Retake**: Entering C writes a single per-`M` timestamp/flag (`m.inCSince = 1`, ~1.5 ns). If a C call remains blocked past the retake threshold, `sysmon` asynchronously detaches `M` and hands its `P` to another idle/new worker `M` — blocking C calls can never starve `GOMAXPROCS`.

### 4.4 Anti-Thread-Pool Explosion & Idle Efficiency
- **Hard Worker `M` Cap**: Active + parked worker threads are strictly bounded by `GOMAXPROCS + detached/syscall Ms`, and **in-flight OS thread spawns are capped at `<= idle Ps`** — preventing goroutine bursts or thundering herds from spawning runaway OS thread pools.
- **Packed 64-Bit `parkState` (`(waiters << 32) | tokens`, `tokens <= waiters`)**: Follows `llgo2`'s waiter-first parking protocol (`m_park_enter()` increments `waiters` before rechecking work queues and calling `futex_wait`/`m_park_exit()`, while `wakep` issues a wake token strictly when `waiters > tokens`, then increments `futexSeq`, then calls `futex_wake`), preserving `tokens <= waiters` on every reachable state with zero lost-wakeup deadlocks within the bounded model (2 workers, 2 items, without injected kernel spurious wakeups; exhaustively verified in [internal/coro/sched_model_test.go](../../internal/coro/sched_model_test.go)).
- **Bounded Adaptive Spinning (`<= 2` Spinning Ms)**: At most 2 `M`s may spin searching for work simultaneously; `wakep` suppresses redundant OS thread wakeups whenever `spinning > 0`, cutting `futex`/`ulock` thrashing under bursty RPC loads.
- **Adaptive Backoff `sysmon` & `0 Hz` `os/signal`**: `sysmon` backs off exponentially when no `M` is blocked in C/syscall; `os/signal` blocks via self-pipe on netpoll (`0 Hz` idle CPU).
- **Deadlock Detection**: Detects `all goroutines are asleep - deadlock!` accurately across netpoll, timers, channels, and `runtime.Goexit` on `main`.

### 4.5 Channels, `select`, `iter.Pull`, Sharded Timers, `sync`, and `synctest`
- **Go 1.23+ `iter.Pull` / `iter.Pull2` (`runtime.newcoro` & `runtime.coroswitch`)**: Native symmetric push-to-pull coroutine handoff integrated directly with `MaySuspend` analysis so unmodified GOROOT `iter.Pull` works cleanly across all three concurrency modes.
- **Channels & 1-Phase `sudog` `select`**: Lock-free parking state transitions (`PARKING → WAITING/WOKEN`), direct unbuffered handoff, compact pooled `select` states for common 2–4 case selects (avoiding 2 KiB GC allocations per short-lived select), and dynamic-threshold `recvq_shards` (upgrading to sharded wait queues only under real contention/depth).
- **64-Shard Per-P 4-ary Min-Heap Timer Wheel**: Cache-line-padded shards (zero cross-core lock contention), lock-free O(1) `Stop()` via single CAS + amortized lazy compaction, Dekker-synchronized exact-deadline futex sleep (`0%` idle CPU, `< 5 µs` firing latency).
- **`sync` & `testing/synctest`**: Lock-free per-P `sync.Pool` (cleaned on GC), futex `sync.Cond` `notifyList` with `seq_cst` Dekker ordering, `runtime.LockOSThread`/`UnlockOSThread`, and full virtual-clock bubble support for Go 1.25+ `testing/synctest`.

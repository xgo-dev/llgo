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
| **`stackless`** *(Default Native & Wasm)* | Full `goir` coroutine lowering (`F$coro` / `F$resume` / `F$rescoro`); lazy frame allocation (0 alloc when non-suspending) | Executes directly on `M`'s native OS stack; zero per-G `mmap` stacks; zero context-switch asm; target-sized uniform frame header (16B on 32-bit, 24B on 64-bit) + Per-G `cframe` arena | Production servers, high-fanout concurrency (millions of Gs), Wasm (zero Asyncify), MCUs |
| **`stackful`** | Skips splitting; lowers `OpGoSpawn` to `runtime.newproc` | Pooled per-G stacks (size configurable via `-goroutine-stack-size` / target `default-stack-size`) with guard pages + tiny arch context-switch asm on the **same `G/M/P` work-stealing scheduler** | C libraries requiring deep re-entrant native stacks across yields |
| **`pthread`** | Skips splitting; lowers `OpGoSpawn` to pooled OS thread + `G` binding | 1:1 OS thread per G (stack configurable via `-goroutine-stack-size` / `-pthread-stack-size`); parks via `futex`/`ulock`/`WaitOnAddress`; optional `P` token cap for `GOMAXPROCS` | `-asan`/`-race` debugging, minimal-transform diagnostics, strict OS-thread affinity |

### 2.2 Stage 5 Coroutine Types, Shared `coro` ↔ `runtime/gc` Frame ABI & `G` Hot Prefix

Concrete Stage 5 concurrency definitions live in [internal/coro/coro.go](../../../internal/coro/coro.go) (`Mode` with `NeedsSplitting()`/`UsesNativeStack()`, `SuspendSite.NeedsLoopSplit()`, `FrameSlot.HasPointers()`, `FrameLayout` with `UsesCFrame()`/`HasPointers()`/`HasLoopSuspend()`/`PtrSlots()`, and frozen-in / fresh-out `Lower`).

**Shared `coro` ↔ `runtime/gc` ABI Contract** (cross-tested across ILP32, Wasm32 W32/J32, and LP64/J64 by [internal/coro/abi_test.go](../../../internal/coro/abi_test.go) against [internal/runtime/gc/gc.go](../../../internal/runtime/gc/gc.go)):
- Coroutine frames are Go-managed structs whose layout and GC bitmap word stride use the target's **Go pointer-storage word width** (`target.Info.WordSize == sizeof(unsafe.Pointer)`), NOT the C physical address width (`target.Info.PtrSize`):
  - **64-bit native & Wasm64 J64 (`js/wasm` + `-tags=llgo.wasm.emscripten.memory64`: `WordSize = 8, AddrSize = 8`)**: 24 bytes — `Child` GC ptr `@0`, `Resume` `@8`, `State` `@16`, `Flags` `@20`, align 8;
  - **Wasm32 W32/J32 (`wasip1/wasm`, `js/wasm` without `memory64`: `WordSize = 8, AddrSize = 4`)**: **24 bytes** — follows official Go WebAssembly's 64-bit word model (`Child @0`, `Resume @8`, `State @16`, `Flags @20`, align 8; valid Memory32 addresses use low 32 bits, high 32 bits zero);
  - **True 32-bit Go word targets (`386`, `Cortex-M`, `riscv32`: `WordSize = 4, AddrSize = 4`)**: 16 bytes — `Child` GC ptr `@0`, `Resume` `@4`, `State` `@8`, `Flags` `@12`, align 4.
- `coro.NewFrameLayout(goWordSize, physAddrSize)` initializes `PtrBitmap` with bit 0 set (`0x01`) for the `Child` pointer at word 0 (width `WordSize`), and additional GC pointer slots are packed contiguously right after the header so `[0, PtrData)` and `PtrBitmap` cover every live pointer root deterministically.
- On every exceptional exit, `internal/lower` is responsible for emitting balanced `ShadowFrame` pops (`gcPush`/`gcPop`) and `in_c_since` unwind exits before Go `defer`/catch execution (verified by Phase 0 positive/negative lowering tests), while `lir.CGU.Verify()` enforces generic `BlockInvoke`/landingpad/SSA structural invariants.

At runtime, all three modes share an identical cache-line-friendly hot prefix on `runtime.g` (`gcFrame`, `suspFrame`, `m`, `deferTop`, `dstackPtr`, `cframePtr`, `noSuspendDepth`, `status`, `goid`), while mode-specific fields (`stackful` stack bounds / `pthread` handle) live conditionally at the tail via build tags so `stackless` never pays cache-line bloat.

---

## 3. Stage 5 Stackless Coroutine Lowering (`internal/coro`)

When `Mode == ModeStackless`, Stage 5 transforms frozen `Opt goir` cleanly in one forward pass (never backtracking to `internal/opt`):

1. **Lazy-Allocation Register-Return ABI**: `F$coro(tls, frame, args...) -> R` executes on the caller's OS stack with **0 heap allocation** and direct register return whenever no suspend occurs; frames are allocated lazily only at the exact moment of blocking.
2. **Per-G `cframe` Side-Stack Arena & Post-Suspend Stack Preservation**:
   - Eligible small non-escaping coroutine frames (`Size <= 512 B`, `PtrData <= 512 B`, `Align <= 16`) allocate from a fast **Per-G `cframe` arena** instead of general GC heap spans, reclaiming in O(1) on resume completion.
   - Local allocations (`NoEscape`, map iterators, temporary boxes) whose lifetimes begin strictly **after** the last reachable suspend point stay on the native OS stack — zero unnecessary promotion into the coroutine frame.
3. **Pre-Split Frame Compression & Rematerialization (C-1)**: Rematerializes pure address/constant/field-offset values after resume instead of spilling them into the frame, and dead-clears pointer slots prior to suspend so dead references never retain heap garbage.
4. **Exact Interference-Graph Slot Coloring**: Uses `(*ssa.Liveness).Interference(f, isTracked)` (interface declared in [internal/ssa/live.go](../../../internal/ssa/live.go); algorithm pending Phase 1) to pack all GC pointers at the front of the frame (minimizing `PtrData` and producing exact `PtrBitmap` while honoring `//go:uintptrescapes`) and color non-overlapping cross-suspend spill values into shared slots. Large functions with excessive cross-suspend spill sets follow the same bounded-memory fallback principle as Stage 6.4 (falling back to linear slot assignment instead of allocating quadratic interference matrices, with a spill-specific threshold tuned independently from Stage 6's 4,096 GC-root cap).
5. **Loop-Reducibility Split (`F$coro` + `F$rescoro`)**: When any suspend site lies inside a loop, separates the hot **reducible CFG** `F$coro` from a cold out-of-line resume state machine `F$rescoro`, preventing irreducible CFGs from disabling LLVM LICM, LoopRotate, and register allocation.
6. **Tail-Call Passthrough & `nosuspend` Sinking**: Pure tail-forwarding wrappers (`$iface` thunks) skip frame generation entirely; `sync.Mutex.Lock` / `RWMutex` fast paths sink `nosuspend` guards into `lockSlow$coro` so uncontended `CAS` stays 3 instructions.
7. **Stackless `reflect.Call` Suspension**: Allows reflective invocations of blocking functions to suspend cleanly without pinning `M`.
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
- **Per-P Coroutine Object Pools**: L1-local `G` freelist with O(1) half-return (32 entries) to the global pool eliminates allocation and lock contention on short-lived goroutines.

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
- **Packed 64-Bit `parkState` (`(waiters << 32) | tokens`, `tokens <= waiters`)**: Follows `llgo2`'s waiter-first parking protocol (`m_park_enter()` increments `waiters` before rechecking work queues and calling `futex_wait`/`m_park_exit()`, while `wakep` issues a wake token strictly when `waiters > tokens`, then increments `futexSeq`, then calls `futex_wake`), preserving `tokens <= waiters` on every reachable state with zero lost-wakeup deadlocks within the bounded model (2 workers, 2 items, without injected kernel spurious wakeups; exhaustively verified in [internal/coro/sched_model_test.go](../../../internal/coro/sched_model_test.go)).
- **Bounded Adaptive Spinning (`<= 2` Spinning Ms)**: At most 2 `M`s may spin searching for work simultaneously; `wakep` suppresses redundant OS thread wakeups whenever `spinning > 0`, cutting `futex`/`ulock` thrashing under bursty RPC loads.
- **Adaptive Backoff `sysmon` & `0 Hz` `os/signal`**: `sysmon` backs off exponentially when no `M` is blocked in C/syscall; `os/signal` blocks via self-pipe on netpoll (`0 Hz` idle CPU).
- **Deadlock Detection**: Detects `all goroutines are asleep - deadlock!` accurately across netpoll, timers, channels, and `runtime.Goexit` on `main`.

### 4.5 Channels, `select`, `iter.Pull`, Sharded Timers, `sync`, and `synctest`
- **Go 1.23+ `iter.Pull` / `iter.Pull2` (`runtime.newcoro` & `runtime.coroswitch`)**: Native symmetric push-to-pull coroutine handoff integrated directly with `MaySuspend` analysis so unmodified GOROOT `iter.Pull` works cleanly across all three concurrency modes.
- **Channels & 1-Phase `sudog` `select`**: Lock-free parking state transitions (`PARKING → WAITING/WOKEN`), direct unbuffered handoff, compact pooled `select` states for common 2–4 case selects (avoiding 2 KiB GC allocations per short-lived select), and dynamic-threshold `recvq_shards` (upgrading to sharded wait queues only under real contention/depth).
- **64-Shard Per-P 4-ary Min-Heap Timer Wheel**: Cache-line-padded shards (zero cross-core lock contention), lock-free O(1) `Stop()` via single CAS + amortized lazy compaction, Dekker-synchronized exact-deadline futex sleep (`0%` idle CPU, `< 5 µs` firing latency).
- **`sync` & `testing/synctest`**: Lock-free per-P `sync.Pool` (cleaned on GC), futex `sync.Cond` `notifyList` with `seq_cst` Dekker ordering, `runtime.LockOSThread`/`UnlockOSThread`, and full virtual-clock bubble support for Go 1.25+ `testing/synctest`.

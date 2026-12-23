# Proposal 04: Standalone Testable Precise GC (`internal/runtime/gc`) & Memory Profiles

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md), [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md)  
> **Package**: `internal/runtime/gc`

---

## 1. Design Goals

1. **Standalone, Host-Testable Pure-Go Package**: `internal/runtime/gc` has zero dependency on LLVM, CGo, or `internal/runtime/overlay` scheduling internals — it compiles and runs comprehensive unit, stress, concurrency, and fuzz tests directly with standard host `go test ./internal/runtime/gc/...`.
2. **Swappable Compile-Time Profiles via `GCModeCaps`**: One clean contract backs built-in `precise` (Native), `linear` (Wasm), `tiny` (Embedded MCU), and `nogc` (hard real-time / minimal firmware), plus optional `bdwgc` (conservative) and `arena` (region/scoped) profiles — eliminating duplicate C runtimes.
3. **100% Precise Root & Heap Scanning (Portable Default) with Cooperative STW**: Zero OS-specific asynchronous thread-suspension hacks (no Mach `thread_get_state` / `SIGURG` register scraping). Portable default across all targets and concurrency modes is 100% precise root and heap scanning (`-gc-root=precise-shadow`); an optional `-gc-root=hybrid-native` A/B mode is scoped strictly to **64-bit Native + `-coro=stackless`** using the exact same cooperative STW self-spill protocol (never async thread suspension).

---

## 2. Narrow, Injectable GC Contract

To allow standalone host testing (with mock memory pages and synthetic object graphs) while compiling to zero-overhead inlined calls in LLGo builds, `internal/runtime/gc` interacts with the OS and scheduler through two minimal contracts defined in [internal/runtime/gc/gc.go](../../internal/runtime/gc/gc.go) (compile-time selected in LLGo builds, interface-injected in host `go test`):
- `PageSource` (`AllocPages`, `FreePages`, `AdviseUnused`) — OS/Wasm/SRAM virtual memory pages (zero libc `malloc` inside STW/mark workers).
- `RootProvider` (`StopTheWorld`, `StartTheWorld`, `ForEachGlobalRoot`, `ForEachGRoot`, `FlushWriteBarrierBuffers`) — cooperative STW and exact root enumeration.
- `Heap` — injectable, host-testable GC heap exposing `Alloc`, `AllocNoScan`, `WriteBarrier`, `WriteBarrierRange`, `TriggerGC`, `SetGCPercent`, `SetMemoryLimit`, `ReadMemStats`, `FreeOSMemory`, `NewWeakHandle`, `AddCleanup`, `SetFinalizer`, `SetMemProfileRate`, and `ReadMemProfile`.

---

## 3. Unified Precise Root Protocol (Works Across All 3 Concurrency Modes & All Backends)

1. **Compiler-Lowered Shrink-Wrapped Shadow Stack (`Stage 6.4` in `internal/lower` + `internal/liveness`)**:
   - Each safepoint-reaching function allocates a minimal stack frame header `{ prev *ShadowFrame, nSlots uint32, nRanges uint32, slots [N]unsafe.Pointer }` linked into the current goroutine's `g.gcFrame`.
   - `internal/liveness` (backed by `internal/ssa` and `internal/bitvec`, strictly on Layer-2 `lir`) consumes `lower`-provided `RootInput{GCRoots, BaseOf, Safepoints, KeepAlives}` (distinguishing Go heap `PhysPtr`s from external raw C pointers, deduplicating interior pointers onto base roots, and extending `KeepAlive`/`uintptrescapes` lifetimes via concrete non-`OpPhi` anchor instructions — rejecting `OpPhi` anchors explicitly) and returns `Plan{ShadowSlots, ValueSlot, Maps[sp]{LivePtrs, Bindings}}` so `lower` knows the exact `(Slot, Value)` spills at each safepoint while reusing slots across non-overlapping roots and omitting shadow frames for `MaySafepoint=false` leaves.
   - **Call-Boundary Root-Handoff ABI Contract**: From the caller's last liveness guarantee to the callee's takeover, every GC-scannable point MUST have an enumerable root. Because `liveness.Analyze` snapshots `atSP` before adding the safepoint call's own arguments, a pointer passed *only* as an argument and dead afterward is omitted from the caller's shadow stack unless listed in `KeepAlives[sp]`. For **Go → Go calls**, the caller may omit dead-after-call pointer arguments provided the callee (including entry stubs, method wrappers, and indirect-call thunks) roots every live pointer parameter before its first safepoint. For **external / C / runtime-C / `//go:uintptrescapes` calls**, `lower` MUST pass the traceable Go pointer or `BaseOf`-resolvable base root in `KeepAlives[sp]` (passing a raw untracked `uintptr` does not automatically register heap provenance; `//go:uintptrescapes` heap-spilling and CGo pinning remain separate Stage 4/6 contracts). Verified formally by [verify/lean/SlotAlloc.lean](../../verify/lean/SlotAlloc.lean) and [internal/liveness/verify_formal_test.go](../../internal/liveness/verify_formal_test.go) across both `4,096` (coloring) and `4,097` (linear fallback) canonical roots.
   - The dense root-interference matrix is capped at 4,096 canonical roots (2 MiB of bit storage per function). Above this limit, liveness gives every root live at any safepoint its own slot, in deterministic value order. This uses linear coloring storage while preserving exact per-safepoint bindings. Block live sets, emitted maps, and the resulting runtime frame are budgeted separately.
   - **Compiler-Guaranteed `runtime.KeepAlive` & `//go:uintptrescapes`**: Extends SSA root liveness explicitly up to the `KeepAlive` barrier so pointers cast to `uintptr` for syscall/C boundaries remain rooted across intervening safepoints.
   - **Cold-Branch Shrink-Wrapping, Helper Specialization & 64-Bit Native `stackless` A/B Evaluation Mode**: Stage 6.4 reuses dominating `tlsPtr` (`wb_ptr_tls` / `tlsPtr + offset`) and moves `gcPush`/`gcPop` off non-safepoint hot paths. Acceptance tests port `llgo2`'s positive/negative cold-branch cases: when only a cold branch contains a safepoint, the hot entry performs zero TLS lookup and zero shadow-stack push/pop; when both branches require roots, an eager entry push is permitted. Specialized multi-slot / non-zeroing helpers (`gcPush1..4`, `gcPushNZ`, `gcPushR1`) remain implementation-level code-size/speed tuning choices. Because 99%+ of suspended goroutine state under `-coro=stackless` already resides in 100%-precise coroutine frames (leaving only bounded `M` native stacks), NewGen keeps `-gc-root=precise-shadow` as the portable default across all targets and concurrency modes (mandatory on Wasm32/64, 32-bit Native, `-coro=stackful`, `-coro=pthread`, formal verification, and future moving GC), while providing an explicit opt-in **`-gc-root=hybrid-native`** A/B measurement mode restricted strictly to **64-bit Native + `-coro=stackless`** (rejected for `stackful`/`pthread`, where parked goroutines keep roots on native stacks without `g.gcFrame`). Under `hybrid-native`, heap, globals, and all coroutine frames stay 100% precise; STW enumerates **every `M` registered on `allM` that currently holds a valid Go native-stack root snapshot** — covering **both** `M`s parked at Go STW safepoints **and** detached/in-C `M`s (`cInC`, `cDetachedSysmon`, `cDetachedSTW`, `cDetachedBoth`) that have handed off their `P` while live Go caller frames still sit on their native OS stack! **Snapshot Storage Lifetime Contract**: before transitioning into `cInC` (or before parking in STW), each `M` calls a leaf assembly helper `rtSaveCalleeRegs(&m.nativeRegs, &m.savedSP)` that spills all callee-saved registers into the **off-stack, per-`M` fixed buffer `m.nativeRegs`** (or an explicit slot allocated in the still-live enclosing Go caller frame, **never** inside a returned helper's dead stack frame that the subsequent C call would overwrite) and records **`m.savedSP` as the enclosing Go caller's live SP** (above the C call frame), then publishes `hasNativeRootSnapshot = true` with release semantics (zero OS thread-suspension hacks). Every STW cycle scans **both `m.nativeRegs` and `[m.savedSP, m.stackTop]`** from entering `cInC` (even after `P` detach!) until `M` atomically regains Go execution authority via `CAS(cInC → cGo)` / `runtime.exitsyscall` and clears `hasNativeRootSnapshot = false` (verified by the `GOMAXPROCS=1` register-pinned detached-`M` scanner-observation positive + skip-snapshot negative mutant test in Proposal `07`). This enables apples-to-apples Phase 0 throughput, binary-size, and compile-time comparison against `llgo2@13f4a17`. `-gc-root` enters the L3 codegen config salt and L4 shared cache bucket (Proposal `07`).
2. **Uniform Scanning Across Concurrency Models & Shared Coro Frame ABI**:
   - `stackless`: under default `-gc-root=precise-shadow`, scans `g.gcFrame` chains on running and detached-in-C `M`s + exact heap/`cframe` coroutine frames (rooted at `g.rootFrame` and traversed along `Child`); under opt-in 64-bit Native `-gc-root=hybrid-native`, scans every `M` on `allM` with `hasNativeRootSnapshot == true` (`m.nativeRegs` + live enclosing Go caller stack `[m.savedSP, m.stackTop]` for both STW-parked `M`s and detached in-C `M`s) + exact heap/`cframe` coroutine frames. In both modes, coroutine frames use the shared, target-parameterized `gc.CoroFrameABIForTarget(goWordSize, physAddrSize)` layout keyed by Go pointer-storage word width (**24B** on 64-bit native & Wasm32 W32/J32/J64 where `WordSize=8`, **16B** on ILP32 targets `386`/`Cortex-M`/`riscv32` where `WordSize=4`; `PtrBitmap` bit 0 set for `Child @0` with pointer-first slot packing) cross-tested by [internal/coro/abi_test.go](../../internal/coro/abi_test.go) (dead pointer slots are zeroed prior to suspend).
   - `stackful` / `pthread`: scans `g.gcFrame` directly for both running and parked goroutines.
3. **Deadlock-Free Cooperative STW (Single-State-Word SC Reference Protocol)**:
   - Mutators poll `gcSTWActive` at strip-mined loop back-edges and allocation slow paths. Each `M` publishes its C-call / detach status in a single Sequentially Consistent atomic state word (`cGo`, `cInC`, `cDetachedSysmon`, `cDetachedSTW`, `cDetachedBoth`, `cGCIdle`):
     - `sysmon` retakes `P` by atomically winning `CAS(cInC → cDetachedSysmon)` **before** releasing `P` (eliminating split `cur_p`/`detached` races);
     - STW confirms an `M` in C via `CAS(cInC → cDetachedSTW)` (or `CAS(cDetachedSysmon → cDetachedBoth)`);
     - Both normal C return and exceptional unwind execute `CAS(cInC → cGo)` on the fast path, trapping to `runtime.exitsyscall` on failure to wait for STW completion and reacquire `P` before executing any Go `defer` or heap access;
     - Any C→Go callback that creates a Go heap return value or panic payload executes in Go while holding `P` (after exiting `cInC`) and registers `oldHolder` (in the runtime EH active-exception slot or pinned C-return root slot) **before** transitioning back into `cInC` to return or unwind through C frames;
     - On exceptional unwind, the GC-traceable pointer stored in `%ex_root_slot` is the Go heap value `ex.val.data` extracted via runtime-owned `@runtime.ehPayloadData` (past the `_Unwind_Exception` header, never via a hardcoded byte offset; and identically for any normal C→Go heap-pointer return). The return boundary publishes `tempRoot` while **keeping `oldHolder` rooted until AFTER `CAS(cInC → cGo)` / `runtime.exitsyscall` confirms STW is not scanning `M`**, then installs `newHolder` (`%eh_slot` or caller Go slot) before releasing `oldHolder` and popping `tempRoot`. Keeping `oldHolder` rooted across `CAS`/`exitsyscall` until `newHolder` is installed already guarantees **Scanner Observation Completeness** regardless of root-table scan order (no artificial freeze assumption); publishing `%ex_root_slot` (`tempRoot`) before `CAS` remains a belt-and-suspenders runtime ABI safeguard for return paths whose `oldHolder` cannot survive `exitsyscall`.
   - Verified exhaustively across 2M / 1P / 1-STW (explicit C→Go callback `oldHolder` registration + normal Go-heap-ptr return + unwind `ex.val.data`) with an explicit 3-step adversarial-order root scanner + `BeforeFork`/runtime-lock composition in [internal/runtime/gc/stw_model_test.go](../../internal/runtime/gc/stw_model_test.go) against three safety invariants (**Execution Authority**, **STW Consistency**, **Scanner Observation Completeness**) plus terminal reachability.
   - Per-M `inAlloc` atomic guard ensures TLAB/bitmap fast-path updates finish atomically before STW scans spans (verified in [internal/runtime/gc/mark_wb_model_test.go](../../internal/runtime/gc/mark_wb_model_test.go)); `BeforeFork` coordinates with STW via `g_gc_fork_state` before acquiring `gcHardLock` to prevent `os/exec` fork deadlocks.

---

## 4. Profile 1: `precise` — Native Multi-Core Concurrent Tri-Color Mark-Sweep

### 4.1 Allocator & Page Management
- **32 Size Classes (8 B .. 4096 B)**: Exact 32-class table formally verified in [verify/lean/SliceGrow.lean](../../verify/lean/SliceGrow.lean) (all classes `>= 16 B` are 16-byte aligned for hardware SIMD vectors, `roundUpSize(x) >= x`, plus post-rounding `checkedAllocBytes` verifying `roundUpSize(count * elemSize) < limit` on 32/64-bit targets so `roundUpSize(2^32 - 1) = 2^32` cannot wrap on Wasm32/ILP32); strictly split into `noscan` spans (0 B per-object GC metadata, never pushed to mark worklists; allocation-site checker enforces pointer-bearing types never use `AllocNoScan`) and `scan` spans (compact out-of-band pointer bitmaps).
- **8 KiB Aligned Spans & O(1) 3-Level Lock-Free Radix Page Table**: 48-bit VA (`11 + 12 + 12 + 13` bits) with release/acquire publication and zero locks on mark lookup; contiguous span pointer vector for cache-friendly parallel sweeping.
- **Lock-Free Per-P `mcache` & Inline Bump-Pointer TLAB**: Fixed-offset TLAB bins allow Stage 6 / LLVM to inline small hot allocations with zero lock contention.
- **Large Objects (`> 4096 B`)**: Backed by **4 MiB coalescing page-run chunks** (1..64 pages = 8..512 KiB), an **8 MiB recycled exact-size large-span cache**, and a **lock-free Per-M large-span cache (`<= 128 KiB`)**, eliminating `mmap`/`munmap` and kernel page-fault overhead on repeated large slice allocations.

### 4.2 Concurrent Tri-Color Hybrid Write Barrier Cycle
- **Yuasa Deletion + Dijkstra Insertion Hybrid Barrier** + **Allocate-Black** during mark phase (with per-M batched write-barrier buffers):
  1. **STW1 (sub-ms)**: Park active mutators, enable `wbEnabled` and allocate-black, scan global/G roots into chunked 4 KiB gray work buffers, immediately resume mutators.
  2. **Concurrent Parallel Mark (0 ms mutator pause)**: Dedicated parallel mark workers drain 4 KiB work-stealing gray buffers with early tree-splitting across P-cores while mutators allocate and run freely.
  3. **STW2 (sub-ms)**: Suspend mutators, flush per-M write-barrier buffers, rescan dirty roots, drain residual gray buffers, disable `wbEnabled`, kick off parallel bitmap sweep, resume mutators.
- **Explicit `runtime.GC()`**: Executes synchronous parallel mark + parallel sweep.

### 4.3 Pacing, `GOMEMLIMIT`, Scavenging, Lifecycle Hooks & Heap Profiling
- **`GOGC` + `GOMEMLIMIT` Adaptive Pacer**: Computes next GC trigger from live heap size, `GOGC`, and soft memory limit (`runtime/debug.SetMemoryLimit`), tightening trigger thresholds gracefully as RSS approaches `GOMEMLIMIT` to suppress peak-RSS spikes.
- **Lock-Free Background `madvise` Scavenger**: Tracks `idleCycles` on free small spans and coalesced page-run chunks and issues `MADV_FREE` / `MADV_DONTNEED` **outside global heap locks** so physical memory returns smoothly without causing mutator latency spikes.
- **Weak Pointers (`weak`), `unique`, `runtime.AddCleanup`, `runtime.SetFinalizer`**:
  - Weak handles deduplicate per target object and clear atomically during mark termination;
  - `unique` canonical map entries integrate via `unique.runtime_registerUniqueMapCleanup` (Go 1.24) and `runtime.AddCleanup` (Go 1.25+);
  - Finalizers and cleanups execute asynchronously on a dedicated system worker goroutine (never inside STW).
- **On-Demand Poisson Heap Allocation Profiler (`runtime.MemProfile` / `MemProfileRate`)**: Linked only when heap profiling is active (zero overhead on unprofiled builds); records 32-frame stack buckets with atomic `alloc_objs` / `free_objs` per size class (updating `free_objs` during sweep) to power `runtime.MemProfile` and `runtime/pprof` heap profiles.

---

## 5. Additional Swappable GC Profiles & Memory-Management Extensibility

### 5.1 Capability-Driven Stage 6.4 Lowering (`Profile.Caps()`)

To allow cleanly swapping between **precise**, **conservative scanning** (such as BDWGC), and **region/bump** allocators without hardcoding GC assumptions into the compiler, every `gc.Profile` exposes a compile-time capability descriptor (`p.Caps() GCModeCaps`, including `NeedsShadowRoots`, `NeedsWriteBarrier`, `NeedsTypeBitmap`, `NeedsThreadReg`, `SupportsWeak`, `SupportsFinalizer`, and `IsConservative()`) defined in [internal/runtime/gc/gc.go](../../internal/runtime/gc/gc.go) and consumed directly by Stage 6.4 (`internal/lower`).

### 5.2 Built-In & Optional Profiles

| Profile | Target / Use Case | Lowering & Runtime Summary |
|---|---|---|
| **`precise`** *(Default Native)* | Servers, CLIs, desktop | Full concurrent tri-color hybrid-WB mark-sweep (`NeedsWriteBarrier=true`, `NeedsShadowRoots=true` under default `-gc-root=precise-shadow`; opt-in `-gc-root=hybrid-native` A/B mode restricted strictly to **64-bit Native + `-coro=stackless`** sets `NeedsShadowRoots=false` and cooperatively saves `m.nativeRegs` + enclosing Go caller `[m.savedSP, m.stackTop]` on every `M` with `hasNativeRootSnapshot == true` — including detached in-C `M`s — while keeping heap, globals, and all coroutine frames 100% precise) |
| **`linear`** | Wasm32 / WASI / `gojs` / Emscripten | Dynamic `memory.grow` + 4 KiB spans + O(1) flat linear page table + exact shadow root stack (~4.8 ms reclaim on 16 MiB churn, zero Asyncify) |
| **`tiny`** | Embedded MCU (Cortex-M, RISC-V, Xtensa) | Dynamic SRAM partitioning from linker `_heap_start.._heap_end`, 16-byte block bitmap (~4.7% RAM overhead, 0 B inline header), O(1) lookup, OOM-proof mark-stack overflow fallback (~3.0 KiB RAM footprint) |
| **`nogc`** | Hard real-time / ultra-tiny MCU | Zero-overhead monotonic bump allocator (`840 B` text / `96 B` bss on Cortex-M4) |
| **`bdwgc`** *(Optional Conservative Adapter)* | Compatibility/benchmarking with Boehm–Demers–Weiser GC | Plugs cleanly via `GCModeCaps{NeedsShadowRoots: false, NeedsWriteBarrier: false, NeedsThreadReg: true}` (~150 LOC thin adapter mapping `Alloc` → `GC_malloc`, `AllocNoScan` → `GC_malloc_atomic`, `TriggerGC` → `GC_gcollect`, plus thread registration). Works naturally under `stackless` and `pthread` (`stackful` requires registering coroutine stack bounds via `GC_push_all_eager`). Strictly opt-in (`-gc=bdwgc`) because it adds external `libgc` dependency and conservative false retention. |
| **`arena`** *(Optional Region / Scoped Arena)* | Short-lived batch tools, game frames, per-request HTTP arenas | Two natural tiers: **(a) Global/Resettable Arena** (`-gc=arena`: bump allocator + `Reset()`, zero barriers/roots); **(b) Scoped Coexisting Arena** (dedicated `SpanArena` regions in the 3-level radix page table ignored by `precise` sweeping, bulk-freed via `arena.Free()`, with optional `mprotect(PROT_NONE)` debug guard against use-after-free). |

### 5.3 Feasibility Discussion: Reference Counting (RC / ARC)

Unlike `precise`, `bdwgc`, `tiny`, `nogc`, and `arena` — which plug cleanly behind `GCModeCaps` + `internal/runtime/gc` — **full Reference Counting (RC/ARC) is not a pure runtime plugin** under standard Go semantics and faces four fundamental constraints:

1. **Interior Pointers**: Go freely creates pointers to struct fields (`&obj.Field`) and sub-slices (`s[5:10]`). Because the pointer does not point to an object header, `retain(p)`/`release(p)` must either perform a radix/span base lookup on every pointer copy/overwrite (high runtime cost) or alter pointer representation (breaking `unsafe.Pointer` and C ABI compatibility).
2. **Reference Cycles**: Go stdlib and user code routinely form cycles (closures, doubly-linked lists, `net/http`, graphs); pure RC leaks memory unless paired with a cycle collector (a localized mark-sweep pass).
3. **Implicit Multi-Goroutine Sharing**: Without Rust-style ownership/`Send`/`Sync`, refcount updates must default to atomic `fetch_add`/`fetch_sub` unless thread-locality escape analysis proves single-goroutine confinement.
4. **Compiler-Wide Lifetime & Unwind Tracking**: RC requires exact `retain`/`release` insertion on every pointer copy, overwrite, scope exit, and **every `panic` unwind landingpad**, plus careful handling of `reflect` and `unsafe.Pointer`.

**Architectural Conclusion**: Because Stage 6.4 (`internal/lower`) already owns SSA liveness, escape results, and `invoke`/`landingpad` lowering, our architecture **does not foreclose future experimental RC / hybrid RC+Cycle-GC research** at Stage 6.4 — while keeping Phase 1–3 focused on the clean, low-complexity `GCModeCaps` profiles (`precise`, `linear`, `tiny`, `nogc`, optional `bdwgc` and `arena`).

---

## 6. Complementary Zero-Heap Optimizations

Coordinated with Stage 4 (`internal/opt` single Escape Analysis):
- **Per-G LIFO Data Side-Stack (`dstack`)**: Non-escaping large buffers (e.g. `io.Copy` 32 KiB buffer) allocate and unwind in O(1) on a per-G side-stack (unwound cleanly on `panic`/`defer`), avoiding both heap GC pressure and bloated coroutine frames.
- **Stack-Allocated Small SwissMap**: Non-escaping small maps allocate backing buckets on the stack / `dstack` with zero heap allocation.
- **Per-P `sync.Pool`**: Lock-free local pools cleared automatically at GC cycle boundaries (with LLVM TSan annotations under `-race`).

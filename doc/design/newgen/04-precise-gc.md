# Proposal 04: Standalone Testable Precise GC (`internal/runtime/gc`) & Memory Profiles

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md), [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md)  
> **Package**: `internal/runtime/gc`

---

## 1. Design Goals

1. **Standalone, Host-Testable Pure-Go Package**: `internal/runtime/gc` has zero dependency on LLVM, CGo, or `internal/runtime/overlay` scheduling internals — it compiles and runs comprehensive unit, stress, concurrency, and fuzz tests directly with standard host `go test ./internal/runtime/gc/...`.
2. **Swappable Compile-Time Profiles via `GCModeCaps`**: One clean contract backs built-in `precise` (Native), `linear` (Wasm), `tiny` (Embedded MCU), and `nogc` (hard real-time / minimal firmware), plus optional `bdwgc` (conservative) and `arena` (region/scoped) profiles — eliminating duplicate C runtimes.
3. **100% Precise Root & Heap Scanning (Default)**: Zero conservative stack/register scanning and zero OS-specific thread suspension hacks (no Mach `thread_get_state` / `SIGURG` scraping).

---

## 2. Narrow, Injectable GC Contract

To allow standalone host testing (with mock memory pages and synthetic object graphs) while compiling to zero-overhead inlined calls in LLGo builds, `internal/runtime/gc` interacts with the OS and scheduler through two minimal contracts (compile-time selected in LLGo builds, interface-injected in host `go test`):

```go
package gc

// PageSource provides OS/Wasm/SRAM virtual memory pages (zero libc malloc inside STW/mark workers).
type PageSource interface {
	AllocPages(bytes, align uintptr) (unsafe.Pointer, error)
	FreePages(ptr unsafe.Pointer, bytes uintptr)
	AdviseUnused(ptr unsafe.Pointer, bytes uintptr) // MADV_FREE / MADV_DONTNEED / MEM_RESET
}

// RootProvider enumerates live roots during STW1/STW2 and coordinates cooperative STW.
type RootProvider interface {
	StopTheWorld()
	StartTheWorld()
	ForEachGlobalRoot(fn func(base unsafe.Pointer, ptrData uintptr, bitmap []byte))
	ForEachGRoot(fn func(gcFrame *ShadowFrame, coroFrame unsafe.Pointer, coroType *TypeDesc))
	FlushWriteBarrierBuffers(fn func(ptr unsafe.Pointer))
}
```

Primary mutator-facing entry points:
- `Alloc(size uintptr, typ *TypeDesc, zero bool) unsafe.Pointer`
- `AllocNoScan(size uintptr, zero bool) unsafe.Pointer`
- `WriteBarrier(slot *unsafe.Pointer, newVal unsafe.Pointer)` (and bulk slice/struct barrier `WriteBarrierRange`)
- `TriggerGC(sync bool)` (`runtime.GC()` vs. background concurrent cycle)
- `SetGCPercent(int) int`, `SetMemoryLimit(int64) int64`, `ReadMemStats(*MemStats)`, `FreeOSMemory()`
- `NewWeakHandle(ptr unsafe.Pointer) *WeakHandle`, `AddCleanup(ptr, fn, arg)`, `SetFinalizer(ptr, fn)`
- `SetMemProfileRate(rate int)` & `ReadMemProfile(dst []MemProfileRecord, inuseZero bool) (int, bool)`

---

## 3. Unified Precise Root Protocol (Works Across All 3 Concurrency Modes & All Backends)

1. **Compiler-Lowered Shrink-Wrapped Shadow Stack (`Stage 6.4` in `internal/lower`)**:
   - Each safepoint-reaching function allocates a minimal stack frame header `{ prev *ShadowFrame, nSlots uint32, nRanges uint32, slots [N]unsafe.Pointer }` linked into the current goroutine's `g.gcFrame`.
   - `internal/ssa` liveness analysis keeps only pointers live across an actual safepoint, deduplicates interior pointers / single-base PHIs into one base root, skips non-heap & immutable caller-rooted args, sinks `gcPush`/`gcPop` off non-safepoint fast paths (shrink-wrapping), and omits shadow frames completely for `MaySafepoint=false` leaves.
   - **Compiler-Guaranteed `runtime.KeepAlive` & `//go:uintptrescapes`**: Extends SSA root liveness explicitly up to the `KeepAlive` barrier so pointers cast to `uintptr` for syscall/C boundaries remain rooted across intervening safepoints.
2. **Uniform Scanning Across Concurrency Models**:
   - `stackless`: scans active `g.gcFrame` chains on running `M`s + exact heap/`cframe` coroutine `PtrBitmap`s for all parked/active frames (dead pointer slots are zeroed prior to suspend).
   - `stackful` / `pthread`: scans `g.gcFrame` directly for both running and parked goroutines.
3. **Deadlock-Free Cooperative STW**:
   - Mutators poll `gcSTWActive` at strip-mined loop back-edges and allocation slow paths; threads currently detached in C/syscalls (`m.inCSince != 0`) are already at a safe point and do not block STW.
   - Per-M `inAlloc` atomic guard ensures TLAB/bitmap fast-path updates finish atomically before STW scans spans; `BeforeFork` coordinates with STW to prevent `os/exec` fork deadlocks.

---

## 4. Profile 1: `precise` — Native Multi-Core Concurrent Tri-Color Mark-Sweep

### 4.1 Allocator & Page Management
- **32 Size Classes (8 B .. 4096 B)**: All classes `>= 16 B` are 16-byte aligned for hardware SIMD vectors; strictly split into `noscan` spans (0 B per-object GC metadata, never pushed to mark worklists) and `scan` spans (compact out-of-band pointer bitmaps).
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

### 5.1 Capability-Driven Stage 6.4 Lowering (`GCModeCaps`)

To allow cleanly swapping between **precise**, **conservative scanning** (such as BDWGC), and **region/bump** allocators without hardcoding GC assumptions into the compiler, every GC profile declares a compile-time capability descriptor consumed by Stage 6.4 (`internal/lower`):

```go
type Profile uint8

const (
	ProfilePrecise Profile = iota // Default Native concurrent tri-color hybrid-WB
	ProfileLinear                 // Wasm linear-memory precise GC
	ProfileTiny                   // Embedded MCU 16B bitmap GC
	ProfileNoGC                   // Zero-overhead monotonic bump allocator
	ProfileBDWGC                  // Optional conservative Boehm-Demers-Weiser adapter
	ProfileArena                  // Optional global/scoped region allocator
)

type GCModeCaps struct {
	NeedsShadowRoots  bool // true: precise, linear;   false: bdwgc, tiny(stack-scan), nogc, arena
	NeedsWriteBarrier bool // true: precise (conc.);   false: bdwgc, stw, tiny, nogc, arena
	NeedsTypeBitmap   bool // true: precise, linear, tiny; false: bdwgc (scan vs noscan only), nogc
	NeedsThreadReg    bool // true: bdwgc (GC_register_my_thread / GC_pthread_create)
	SupportsWeak      bool
	SupportsFinalizer bool
}

func (p Profile) Caps() GCModeCaps
func (c GCModeCaps) IsConservative() bool { return !c.NeedsShadowRoots && !c.NeedsTypeBitmap }
```

### 5.2 Built-In & Optional Profiles

| Profile | Target / Use Case | Lowering & Runtime Summary |
|---|---|---|
| **`precise`** *(Default Native)* | Servers, CLIs, desktop | Full concurrent tri-color hybrid-WB mark-sweep (`NeedsShadowRoots=true`, `NeedsWriteBarrier=true`) |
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

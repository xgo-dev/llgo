# Proposal 05: Go-First Zero-Libc Runtime Overlay, Zero-`libffi` Reflection, Hybrid DWARF EH & Per-Site `CFence`

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: Proposals `01`–`04`  
> **Packages**: `internal/runtime/overlay`, `internal/runtime/sys`, `internal/linker` (static `.a` cfence analyzer)

---

## 1. Minimal 3-Package Overlay & Go 1.24+ Compatibility

### 1.1 Overlay Boundary
LLGo NewGen overlays **strictly three standard-library packages** — zero source patches to GOROOT:
1. **`runtime`**: Go-first core implementing scheduler, channels, maps bridge, timers, netpoll bridge, reflection/RTTI helpers, `GODEBUG`, `crypto/fips140`/`chacha8rand` hooks, stack traces, `pprof`, `metrics`, `trace`, `synctest`, and `gc` integration. Reuses pure-Go GOROOT files (`complex.go`, `float.go`, `utf8.go`) directly via overlay view.
2. **`plugin`**: Thin `dlopen`/`dlsym` dynamic plugin loader (`plugin.Open` / `Lookup`).
3. **`runtime/cgo`**: Minimal compile-time stub (`Handle`, `Incomplete`, symbol stubs) so `import "C"` compiles cleanly while actual C calls bypass `_cgo_runtime_cgocall` completely (Proposal `01`).

All remaining stdlib packages (`net/http`, `os`, `syscall`, `sync`, `reflect`, `encoding/json`, `crypto/*`, `time`, `testing/synctest`, `simd/archsimd`, `unique`, `weak`) compile **unmodified directly from GOROOT**.

Only `internal/runtime/*` (`ScopeRuntime`) and GOROOT standard-library / overlay packages (`ScopeStdPatch`, matching Go's `-std` trust boundary where `GOROOT` is trusted toolchain input) are permitted to use `//llgointernal:*` directives (such as `//llgointernal:tls` for OS thread-local slots and `//llgointernal:gls` for goroutine-local slots on `runtime.g`), `llgointernal.*` builtins, and stdlib `//go:cgo_*` import directives (see Proposal `01`, Section 4); ordinary user packages (`ScopeUser`) are strictly restricted to the disjoint public `//llgo:*` / `llgo.*` surface.

### 1.2 Go 1.24+ Version-Tag Strategy & Automated Contract Audit
- Floor is **Go 1.24+**, eliminating legacy pre-SwissMap `hmap`/`bmap`, pre-1.23 `abi.ITab`/`HostLayout`/`timer`, and `runtime/internal/atomic` compatibility layers (~650 LOC removed).
- Minor differences across Go 1.24, 1.25, 1.26, and 1.27+ (~40–100 LOC total of 1-line linkname forwarders) live in standard version-tagged Go files (`//go:build !go1.25`, `//go:build go1.25`, `//go:build !go1.26`, `//go:build go1.27`) — eliminating hardcoded driver file-selection tables.
- **Automated GOROOT Contract Audit**: CI scans every cross-package `//go:linkname ... runtime.*` in the target GOROOT and verifies matching symbol & signature coverage in `internal/runtime/overlay`, surfacing breakage immediately when upgrading to Go 1.28+.

---

## 2. Go-First, Zero-Libc-Preferred System Layer (`internal/runtime/sys`)

NewGen pushes all high-level runtime logic into pure Go and shrinks platform glue to a minimal, zero-libc-preferred `sys` layer:

| Platform | Primary OS Interface (No libc wrappers) | Minimal Assembly Stubs |
|---|---|---|
| **Linux (`amd64`, `arm64`)** | Direct kernel syscalls (`mmap`, `munmap`, `madvise`, `futex`, `clone`, `rt_sigaction`, `epoll_*`, `clock_gettime`, `write`, `exit_group`) — **pure-Go binaries have zero glibc/musl dependency** | Raw syscall entry, `clone` thread bootstrap, `sigpanic` trampoline, tiny `llgo_setjmp`/`llgo_longjmp` (~20 insns), `reflectcall`/`makefunc` ABI stub, optional `stackful` context switch |
| **macOS (`arm64`, `amd64`)** | Direct `//go:linkname` to Apple `libSystem.B.dylib` (`_mmap`, `___ulock_wait`, `_pthread_create`, `_kevent`, `_sigaction`, `_write`) — follows Apple's stable ABI without C glue | `sigpanic` trampoline, `__unwind_info` register restore, tiny `llgo_setjmp`/`llgo_longjmp`, `reflectcall`/`makefunc` ABI stub, optional `stackful` switch |
| **Windows (`amd64`, `arm64`, `386`)** | Direct `//go:linkname ... stdcall.*` to `kernel32.dll` / `ntdll.dll` (`VirtualAlloc`, `WaitOnAddress`, `CreateThread`, `CreateIoCompletionPort`, `AddVectoredExceptionHandler`) — **zero MSVCRT/UCRT dependency** | VEH fault trampoline, `reflectcall`/`makefunc` ABI stub, optional `stackful` switch |
| **Wasm / Embedded** | `//go:wasmimport` (WASI / `gojs` / Emscripten) or linker-script/MMIO symbols | MCU vector table / startup stub |

### Process, Signal, Environment & Stdlib Subsystem Hooks
- **`BeforeFork` vs. GC STW Deadlock Prevention**: Coordinates `syscall.forkLock` with cooperative GC STW via `gcForkState` (`gcBeforeFork` / `gcAfterFork` / `gcAfterForkInChild`, plus isolated Linux COW reset `gcAfterCOWForkInChild` and STW gate helpers `gcForkEnterSTW` / `gcForkLeaveSTW`) before acquiring `gcHeapLock`, so child processes forked via `os/exec` never deadlock holding a GC lock.
- **`0 Hz` Event-Driven `os/signal`**: Signal handler writes 1 byte to a self-pipe; `os/signal.signal_recv` parks on the netpoller (zero 10 kHz polling, 0% idle CPU, preserving adaptive `sysmon` backoff).
- **Hardware Fault Recovery (`sigpanic`)**: Converts `SIGSEGV`/`SIGBUS`/`SIGFPE` (Unix) and VEH faults (Windows) into recoverable Go runtime panics with exact fault-PC stack traces.
- **`GODEBUG` Integration (`internal/godebug`)**: Reads initial `GODEBUG=...` from process env, hooks live updates (`os.Setenv("GODEBUG", ...)`), registers live `IncNonDefault` callbacks via `internal/godebug.registerMetric`, and exports them to `runtime/metrics` (`/godebug/non-default-behavior/*:events`).
- **`crypto/fips140`, `crypto/subtle`, `internal/chacha8rand`, `internal/cpu` Hooks**:
  - Lazy-seeded `runtime.rand` / `bootstrapRand` / `fastrand64` backed by unmodified GOROOT `internal/chacha8rand` (NEON/AVX2 assembly where available; dead-stripped cleanly when unused);
  - `crypto/fips140` indicator/bypass hooks, `crypto/internal/sysrand.fatal`, `crypto/subtle` hooks, and `runtime.getAuxv` / CPU HWCap detection feeding `internal/cpu` and Stage 4 FMV.
- **Zero-`libffi` `reflect.Value.Call`, `reflect.MakeFunc`, `reflect.Value.Method` & Dynamic Types**:
  - `runtime.reflectcall` is implemented in pure Go (`reflectcall.go` + per-ABI dispatchers `reflectcall_arm64.go`, `reflectcall_amd64.go`, `reflectcall_windows_amd64.go`, `reflectcall_generic.go`), invoking Go closures, top-level functions, and bound methods through normal indirect Go calls that populate `gTLS.closureCtx` via `runtime.setClosureCtx` with **zero `libffi` dependency** and full stackless coroutine suspension support;
  - Complete `reflect.typelinks`/`compiledTypelinks`/`addReflectOff` supporting dynamic type construction (`StructOf`, `SliceOf`, `MapOf`, `FuncOf`, `ChanOf`, `ArrayOf`) and `reflect.Select`.

---

## 3. Hybrid DWARF EH, Open-Coded Defer & Fast Unwinding

### 3.1 Normal Path (Zero Overhead)
- **Open-Coded Defer**: Functions with bounded static `defer`s store a stack bitmask and inline deferred calls on normal return (zero heap allocation, zero `setjmp`). Dynamic/loop defers spill to a compact per-frame list.
- **Native DWARF EH (`darwin`, `linux` `arm64`/`amd64`)**: `Stage 6.3` lowers deferred frames to Itanium `invoke`/`landingpad` with acyclic unwind edges (preventing LLVM `-O3` loop-unswitch miscompiles). Non-DWARF targets (`windows`, `wasm`, bare-metal) use SJLJ / SEH transparently via the same `goir` input.
- **Zero-`dyld` Single-Pass Darwin `__unwind_info` Fast Unwinder**: Caches the main executable's `__unwind_info` table and unwinds Go→Go frames directly in ~100 ns (bypassing Apple `libunwind`'s ~7 µs `dyld` lookup, ~3× faster than Stock Go), seamlessly falling back to `_Unwind_RaiseException` only when encountering foreign C/C++ frames.

### 3.2 Per-Call-Site C-Boundary Unwind Fence (Mixed `.so`/`.dylib`, Static `.a`, Transitive Chains & `dlopen`)

When Go calls C/C++ and a C→Go callback panics or calls `runtime.Goexit()`, standard DWARF unwinding works at zero cost whenever every intervening C frame carries unwind tables — but aborts if any frame lacks `.eh_frame`/`__unwind_info` (e.g., Alpine `musl` `bsearch`/`qsort`, `-fno-unwind-tables` libraries, hand-written `.S` without `.cfi_*`) or crosses a C++ `noexcept` boundary.

NewGen builds in the **per-call-site epoch-isolated unwind fence**:

1. **Per-Site Epoch Token Fast Path & Saturation Rule (Zero `setjmp` Contamination, Zero 4-Byte Wraparound)**:
   - Global odd epoch counter `__llgo_cfence_safe_token` (`uint32`) starts at `1`, advances by `+2` through active odd epochs `1, 3, ..., 0xFFFF_FFFD` on late registration or unsafe `dlopen`, and **saturates permanently at `SATURATED = 0xFFFF_FFFF`** (never wrapping back to `1`).
   - Each blocking C call site (`import "C"` or `//go:linkname C.xxx`, excluding `IsNoCFenceC`, `IsAllowlistedNonBlockingC`, `#cgo nocallback`, and `//llgo:nonblocking`) has a 4-byte static `site` token (`UNINIT = 0`):
     - `tok != 0xFFFF_FFFF && site == tok` → **SAFE**: direct C call (~1.3–1.8 ns, **0 `setjmp`**, **0 stack frame**, tail-callable), even when unrelated unsafe `.so`/`.a` libraries coexist in the same process.
     - `site == tok + 1` (always even and strictly in `[2, 0xFFFF_FFFE]`, **never colliding with `UNINIT = 0`**) or `tok == 0xFFFF_FFFF` → **FENCED**: out-of-line cold wrapper pushes a fence using our tiny hand-written asm `llgo_setjmp`/`llgo_longjmp` (zero libc `<setjmp.h>` dependency; ~7.5–10 ns, ~2× faster than Stock Go CGo).
     - `site == 0` or stale epoch → probes once and caches `t0` or `t0 + 1` (when `t0 != 0xFFFF_FFFF`).
   - **Mandatory Synchronization Order** (formally verified in [verify/lean/CFenceEpoch.lean](../../verify/lean/CFenceEpoch.lean) and [internal/lower/cfence_model_test.go](../../internal/lower/cfence_model_test.go)): the loader MUST publish the newly loaded unsafe DSO metadata **before** advancing `__llgo_cfence_safe_token`, and a slow-path probe MUST read `t0 = load(__llgo_cfence_safe_token)` **before** inspecting DSO tables (publishing `t0`, never a post-probe token).
   - Pure-Go binaries and callback-free `//go:linkname` binaries never reference fence code (**0 bytes / 0 `setjmp` symbols**).
   - Override escape hatch: `LLGO_C_FENCE=0` (force off) / `LLGO_C_FENCE=1` (force on).
2. **Conservative Multi-Layer Safety Classification**:
   - **Link-Time Static Archive Analyzer (`internal/linker`)**: Pure-Go `ar` (Unix/BSD/GNU + macOS fat) + Mach-O/ELF inspector analyzes external `.a`/`.o` files, checks `__compact_unwind` (`UNWIND_MODE_NONE`), `.eh_frame` FDE counts, and foreign personalities (`__gxx_personality_v0`, etc.), computes fixed-point transitive closure across `.a → .a` and `.a → .so/.dylib`, and emits a tiny cached metadata `.o` (~1 KiB) containing **only text symbols actually referenced by `objs`** (0 dead archive members pulled; 0 ms/0 B fast path when no external `.a`/`.o` exists).
   - **Runtime DSO & `dlopen` Probing**:
     - Darwin: `_dyld_register_func_for_add_image` tracks non-shared-cache images, bumps `safe_token += 2` whenever an unsafe image loads (including `dlopen()`), and walks transitive `LC_LOAD_DYLIB` graphs per target PC.
     - Linux glibc: `dl_iterate_phdr` + per-PC weak `_Unwind_Find_FDE` (catching mixed `.c` + no-`.cfi` `.S` inside a `.so`) + transitive `DT_NEEDED` DFS.
     - Linux non-glibc (`musl`/Bionic): conservatively fenced.
     - Unregistered executable code / unknown JIT PCs: conservatively fenced if any unsafe DSO/archive exists in the process.
3. **Go-Parity C-Stack Discard & Stack Traces**:
   - On panic inside a fenced C→Go callback, the callback boundary intercepts the exception, `llgo_longjmp`s across broken/no-FDE C frames back to the outer Go fence (discarding the unwound C stack frames, matching Go's semantics), restores `M`/GC/defer state, and rethrows via native DWARF EH.
   - Frame-pointer bridging across broken-FP foreign frames + internal wrapper filtering (`$cfence`, `$ccb`, `crosscall2`, `_cgoexp_`) guarantees `debug.Stack()` and uncaught panic traces match Stock Go cleanly.

---

## 4. Zero-`dladdr` Stack Traces, All-Goroutine Capture, `.pcln`, `pprof`, `metrics` & `trace`

- **Per-Package Dead-Strippable `.pcln`**: Emits compact PC-to-function/file/line tables linked via ELF `SHF_LINK_ORDER`, Mach-O subsections, or COFF associative COMDAT so linker GC strips unused package metadata automatically (keeping `hello` ~32 KiB and `net/http` ~1.4 MiB).
- **DWARF `InlTree` Support**: Encodes inline call trees alongside `.pcln` so `runtime.CallersFrames`, `debug.Stack()`, and `pprof` accurately reconstruct inlined Go call stacks at `-O2`/`-O3`.
- **Zero-`dladdr` O(1) `runtime.Callers` / `FuncForPC` + PE/ELF `.symtab` Fallback**: Binary-searches the linked `.pcln` table directly without `dladdr` locks; when `.pcln` is disabled or resolving foreign C frames on Windows/Linux, falls back cleanly to a cached PE COFF / ELF `.symtab` binary search.
- **Live All-Goroutine / All-Thread Stack Capture (`runtime.Stack(buf, true)` & `GoroutineProfile`)**: Captures live stacks across both active worker threads (including ARM64 leaf-function `LR` recovery) and parked goroutines with accurate `waitReason` annotations and `pprof` goroutine labels.
- **`runtime/pprof`, `runtime/metrics`, `runtime/trace` & `runtime/debug`**:
  - Async-signal-safe `SIGPROF` CPU profiling (zero `dladdr` in signal context), Poisson Heap (`MemProfile`), Block (`SetBlockProfileRate`), Mutex (`SetMutexProfileFraction`), and Goroutine profiles;
  - `runtime/metrics` live scheduler, GC, heap, and memory counters (`/sched/*`, `/gc/cycles/{total,forced,automatic}`, `/gc/gogc`, `/gc/gomemlimit`, `/gc/heap/*`, `/memory/classes/*`) plus live `/godebug/non-default-behavior/*:events` callbacks; CPU/mutex timing classes (`/cpu/classes/*`, `/sync/mutex/wait/total`) and histogram buckets currently return lightweight zero placeholders;
  - `runtime/trace` hooks (`StartTrace`, `StopTrace`, `ReadTrace`), `runtime.SetCgoTraceback`, and `runtime/debug` (`SetMaxStack`, `SetMemoryLimit`, `FreeOSMemory`, `ReadBuildInfo`).

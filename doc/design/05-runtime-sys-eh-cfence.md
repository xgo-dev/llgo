# Proposal 05: Go-First Zero-Libc Runtime Overlay, Zero-`libffi` Reflection, Hybrid DWARF EH & Per-Site `CFence`

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: Proposals `01`–`04`  
> **Packages**: `internal/runtime/overlay` (`_files/{runtime,plugin,runtime_cgo}`), `internal/objpcln`, `internal/linker` (static `.a` cfence analyzer)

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

## 2. Go-First, Zero-Libc-Preferred System Layer (`internal/runtime/overlay/_files/runtime/`)

LLGo pushes all high-level runtime logic into pure Go and shrinks platform glue to minimal, zero-libc-preferred OS files (`os_*.go`, `fault_*.go`, `signal_*.go`, `netpoll_*.go`, `syscall_windows*.go`, `eh_*.go`) inside `internal/runtime/overlay/_files/runtime/`:

| Platform | Primary OS Interface (No libc wrappers) | Minimal Assembly / Runtime Stubs |
|---|---|---|
| **Linux (`amd64`, `arm64`)** | Direct kernel syscalls (`mmap`, `munmap`, `madvise`, `futex`, `clone`, `rt_sigaction`, `epoll_*`, `eventfd`, `clock_gettime`, `write`, `exit_group`); hosted worker `M`s probe libc `pthread_create` via `extern_weak` while freestanding / `-static` pure-Go binaries fall back to raw `clone(2)` with zero glibc/musl dependency | Raw syscall entry, `clone` thread bootstrap, `sigpanic` trampoline, tiny `llgo_setjmp`/`llgo_longjmp` (~20 insns), `reflectcall`/`makefunc` ABI stub |
| **macOS (`arm64`, `amd64`)** | Direct `//go:linkname` to Apple `libSystem.B.dylib` (`_mmap`, `___ulock_wait`, `_pthread_create`, `_kevent`, `_sigaction`, `_write`) — follows Apple's stable ABI without C glue | `sigpanic` trampoline, tiny `llgo_setjmp`/`llgo_longjmp`, `reflectcall`/`makefunc` ABI stub |
| **Windows (`amd64`, `arm64`, `386`)** | Direct `//go:linkname ... stdcall.*` to `kernel32.dll` / `ntdll.dll` (`VirtualAlloc`, `SRWLOCK` + `CONDITION_VARIABLE` futex, `CreateThread`, `GetCurrentThreadStackLimits`, `CreateIoCompletionPort`, `GetQueuedCompletionStatusEx`, `PostQueuedCompletionStatus`, `AddVectoredExceptionHandler`, `SetConsoleCtrlHandler`, `syscall.syscalln` hooks) — **zero MSVCRT/UCRT or `synchronization.lib` dependency** | Pure-Go Win64 VEH fault recovery (`fault_windows.go`), Win64 SEH unwind/backtrace (`eh_windows_amd64.go`, `eh_recover_windows_amd64.go`, `eh_backtrace_windows_amd64.go`), `reflectcall_windows_amd64.go` |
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

### 2.1 Hosted Linux Worker `M` `pthread_create` via `extern_weak` *(Implemented, `#3512`)*
- **Why Raw `clone(2)` Alone Breaks Hosted CGo**: Worker `M`s spawned via raw `clone(2)` carry only LLGo's TLS block without a glibc/musl `pthread_t` TCB, causing `%fs:0x10` (`THREAD_SELF`) `SIGSEGV` whenever an unpinned CGo goroutine or unpinned `main()` migrates to a worker `M` and calls libc APIs (`pthread_join`, `pthread_self`, `errno`, locale, C++ `thread_local`).
- **Why `!freestanding` Build Tags Alone Fail**: Programs that omit importing `"runtime"` (including CGo binaries) build the runtime via `getOrBuildRuntimeUnit()` with `Freestanding: true`, while freestanding `-nostdlib` / `CRTNone` or `-static` pure-Go binaries may still import `"runtime"`. A build-tag split alone either leaves CGo workers without a TCB or creates undefined `pthread_*` link errors in zero-libc links.
- **Weak External Probing ([os_linux_thread_clone.go](../../internal/runtime/overlay/_files/runtime/os_linux_thread_clone.go))**: Declares `//llgointernal:weak` + `//llgo:nonblocking` `C.pthread_create`, `C.pthread_detach`, and `C.pthread_attr_*` symbols probed through static `//llgo:cdecl` function-pointer globals. This emits direct `extern_weak` relocations without setting `RawSummary.HasCCallback`, without wrapper thunks, and without turning `osThreadStart`/`rtWakeP` into suspending calls. Hosted/CGo binaries bind libc `pthread_create` so every worker `M` gets a valid TCB (guarding optional `pthread_attr_*`/`pthread_detach` individually for `-static` `libc.a` links and never falling back to raw `clone(2)` on transient `pthread_create` failure), while zero-libc freestanding / `-nostdlib` / static pure-Go builds observe `nil` and fall back seamlessly to raw `clone(2)`.

### 2.2 Unix Default `SIGPIPE` Handling & `os.sigpipe` *(Implemented, `#3513`, `#3535`)*
- At startup on hosted Unix (`darwin || linux`), `rtSigInitDefault()` in [signal_unix.go](../../internal/runtime/overlay/_files/runtime/signal_unix.go) installs `rtSigHandler` (with `SA_RESTART`) — explicitly **not** `SIG_IGN` — for `SIGPIPE` (`13`) whenever the inherited disposition is `SIG_DFL` (leaving inherited `SIG_IGN` or custom C handlers intact).
- Unwatched `SIGPIPE` returns cleanly from `rtSigHandler`, so writes to peer-closed sockets and pipes return `syscall.EPIPE` instead of exiting with code `141`, while POSIX `execve` resets caught handlers to `SIG_DFL` in child processes and `os/signal` (`Notify`/`Stop`/`Reset`/`Ignore`/`Ignored`) preserves `rtSigPipeDefault` and Stock-Go `signal.Ignored(syscall.SIGPIPE)` behavior.
- `os.sigpipe` (`stdlib_hooks.go` -> `rtSignalSigpipe` in [signal_unix.go](../../internal/runtime/overlay/_files/runtime/signal_unix.go), no-op stub in [signal_other.go](../../internal/runtime/overlay/_files/runtime/signal_other.go)) handles broken stdout/stderr (`fd 1`/`fd 2`) `syscall.EPIPE` writes: it returns cleanly when `SIGPIPE` is ignored (`os/signal.Ignore`, inherited `SIG_IGN`, or a custom C handler), enqueues `SIGPIPE` when watched via `os/signal.Notify`, and otherwise resets `SIGPIPE` to `SIG_DFL` and re-raises `SIGPIPE` (with PID 1 `osExit(128 + SIGPIPE)` fallback) to match Go and POSIX CLI pipeline termination semantics.

### 2.3 Windows Native IOCP `netpoll`, Win32 Multi-M, VEH Faults & Console Signals *(Implemented, `#3511`, `#3524`, `#3533`, `#3562`, `#3571`)*
- **Native Single-Token IOCP `netpoll` ([netpoll_windows.go](../../internal/runtime/overlay/_files/runtime/netpoll_windows.go), [netpoll.go](../../internal/runtime/overlay/_files/runtime/netpoll.go))**: Implements `netpollInit`/`Open`/`Close`/`Arm`/`Break`/`Poll`/`WaitCanceled` over `kernel32.dll` `CreateIoCompletionPort`, `GetQueuedCompletionStatusEx`, and `PostQueuedCompletionStatus`. Leading struct layouts match Go 1.24–1.27 `syscall.Overlapped`, `internal/poll.operation`, and pointer-free `OVERLAPPED_ENTRY` (zero GC roots on the 64-entry global completion array). Completion keys use low-2-bit tagging (`winNetpollKeyBreak`, `winNetpollKeyReadyTag`, `winNetpollKeySignal`) to verify `op.pd == keyPD`, dispatch console signals, forward stolen `winNetpollKeyBreak` packets when `rtNetpollOwnerM != callerM`, and ignore foreign packets; `winNetpollWakeSig` coalesces wakeups and blocking multi-M pollers transition cleanly through `rtReleasePIdle`/`mCStateIdle`/`rtExitIdleM`/`rtEnsurePForGo` for STW GC safety. Cancellation uses `pd.rg`/`pd.wg` (`pollReadyPtr()`) as the **single atomic completion token** with zero side table (`#3571`, matching Stock Go's `poll_runtime_pollWaitCanceled`): `netpollWaitCanceled` waits until `rtAtomicCasPtr(gpp, readyPtr, nil)` succeeds, `netpollPollDispatch` advances `winCancelSeq` and wakes `winCancelWaiters` strictly after `rtPollCollectOne` publishes `readyPtr`, and `rtPollTryPark` checks `e != pollErrClosing` before consuming `readyPtr` so recycled `pollDesc` handles never suffer `WSA_IO_INCOMPLETE` races or close-path deadlocks (exhaustively verified by the 71-state BFS model [TestFormalWindowsIOCPCancelAndReuseModel](../../internal/runtime/overlay/windows_netpoll_cancel_model_test.go) with 2 negative mutants).
- **256-Bucket `SRWLOCK + CONDITION_VARIABLE` Futex ([os_windows.go](../../internal/runtime/overlay/_files/runtime/os_windows.go))**: Uses direct `kernel32.lib` `//llgo:nonblocking` `stdcall.*` bindings (`AcquireSRWLockExclusive`/`ReleaseSRWLockExclusive`, `SleepConditionVariableSRW`, `WakeConditionVariable`/`WakeAllConditionVariable`) rather than `WaitOnAddress` (requiring non-default `synchronization.lib`) or indirect `GetProcAddress("WaitOnAddress")` calls (which violate LLGo's `NoUnwind` audit and Color-1 `FlagNonBlock` invariants in `rtMutex.lockSlow`). Per-bucket `addr` + `distinct` tracking preserves single-waiter wakeup when uncollided while falling back to `WakeAllConditionVariable` on hash collisions (zero lost wakeups), saves/restores `GetLastError`/`SetLastError` around waits, and is exhaustively verified by a 182-state BFS model (`TestFormalWindowsFutexBucketModel`).
- **Win32 Multi-M Threading, `syscall` Hooks, SEH/Backtrace, Win64 VEH & Console Signals**:
  - Uses `CreateThread` (`STACK_SIZE_PARAM_IS_A_RESERVATION`, 2 MiB reserve) + `CloseHandle`, `GetCurrentThreadStackLimits`, and overflow-safe timeout clamping below `INFINITE`;
  - Wires Windows `syscall.syscalln` and Go 1.24–1.27 `syscall` hooks ([syscall_windows.go](../../internal/runtime/overlay/_files/runtime/syscall_windows.go), `syscall_windows_{64,386}.go`, `compat_syscall_windows_*.go`), Win64 SEH unwind/recover/backtrace ([eh_windows_amd64.go](../../internal/runtime/overlay/_files/runtime/eh_windows_amd64.go), `eh_recover_windows_amd64.go`, `eh_backtrace_windows_amd64.go`), and Windows `pprof` sampling (`pprof_sampling_windows.go`) (`#3524`);
  - Implements pure-Go Win64 Vectored Exception Handler hardware fault recovery ([fault_windows.go](../../internal/runtime/overlay/_files/runtime/fault_windows.go), `#3533`) covering `SetPanicOnFault`, low-page nil faults, integer divide-by-zero, and integer overflow;
  - Implements Windows console control signal delivery for `os/signal` ([signal_windows.go](../../internal/runtime/overlay/_files/runtime/signal_windows.go), `#3562`) via `SetConsoleCtrlHandler`, atomic pending/wanted/ignored bitmasks, and IOCP `winNetpollKeySignal` wakeups (`0 Hz` idle wait and atomic `Stop` quiescence).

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
   - **0-Callback CGo `$cfence` Elision (`#3561`)**: When closed-world IPA proves `facts.HasCCallback() == false` (and `!PluginHostOpenWorld`), [internal/lower/cgo_call.go](../../internal/lower/cgo_call.go) elides per-site `$cfence` guards and wrappers completely on blocking C calls (preserving only single-state-word `m.cState` transitions), so pure-Go and callback-free CGo binaries emit **0 bytes / 0 `setjmp` symbols**.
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

## 4. Zero-`dladdr` Stack Traces, All-Goroutine Capture, Compact `.llgo_pcln` v2, `pprof`, `metrics` & `trace`

- **Compact Deduplicated Dead-Strippable `.llgo_pcln` v2 (`#3553`, [internal/objpcln/compact_encode.go](../../internal/objpcln/compact_encode.go))**: Emits compact v2 per-function payloads linked via ELF `SHF_LINK_ORDER`, Mach-O subsections, or COFF associative COMDAT (`patch_{elf,macho,coff}.go`) so linker GC strips unused package metadata automatically. V2 encodes self-relative 4-byte PC-relative prefix-split string atoms (`0x01` dot-joined symbol prefixes, `0x02` slash-joined file directory prefixes), compact fast-byte/variable line streams with zigzag deltas and single-line header flags, and topologically deduplicated non-overlapping inline call-tree intervals decoded by `pclntab.go`.
- **Freestanding Native `.llgo_pcln` Decoding (`#3562`)**: Splits core `.llgo_pcln` table lookup and symbol decoding into [pclntab_sym.go](../../internal/runtime/overlay/_files/runtime/pclntab_sym.go) + [pclntab_stub_native.go](../../internal/runtime/overlay/_files/runtime/pclntab_stub_native.go) so native freestanding binaries (`darwin`/`linux`/`windows`) that do not import `"runtime"` still resolve function names and panic traces cleanly without `dladdr`.
- **DWARF `InlTree` Support**: Encodes inline call trees alongside `.llgo_pcln` v2 so `runtime.CallersFrames`, `debug.Stack()`, and `pprof` accurately reconstruct inlined Go call stacks at `-O2`/`-O3`.
- **Zero-`dladdr` O(1) `runtime.Callers` / `FuncForPC` + PE/ELF `.symtab` Fallback**: Binary-searches the linked `.pcln` table directly without `dladdr` locks; when `.pcln` is disabled or resolving foreign C frames on Windows/Linux, falls back cleanly to a cached PE COFF / ELF `.symtab` binary search.
- **Live All-Goroutine / All-Thread Stack Capture (`runtime.Stack(buf, true)` & `GoroutineProfile`)**: Captures live stacks across both active worker threads (including ARM64 leaf-function `LR` recovery) and parked goroutines with accurate `waitReason` annotations and `pprof` goroutine labels.
- **`runtime/pprof`, `runtime/metrics`, `runtime/trace` & `runtime/debug`**:
  - Async-signal-safe `SIGPROF` CPU profiling (zero `dladdr` in signal context), Poisson Heap (`MemProfile`), Block (`SetBlockProfileRate`), Mutex (`SetMutexProfileFraction`), and Goroutine profiles;
  - `runtime/metrics` live scheduler, GC, heap, and memory counters (`/sched/*`, `/gc/cycles/{total,forced,automatic}`, `/gc/gogc`, `/gc/gomemlimit`, `/gc/heap/*`, `/memory/classes/*`) plus live `/godebug/non-default-behavior/*:events` callbacks; CPU/mutex timing classes (`/cpu/classes/*`, `/sync/mutex/wait/total`) and histogram buckets currently return lightweight zero placeholders;
  - `runtime/trace` hooks (`StartTrace`, `StopTrace`, `ReadTrace`), `runtime.SetCgoTraceback`, and `runtime/debug` (`SetMaxStack`, `SetMemoryLimit`, `FreeOSMemory`, `ReadBuildInfo`).

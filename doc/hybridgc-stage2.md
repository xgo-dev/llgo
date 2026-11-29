# Opt-in Concurrent Hybrid Garbage Collector (`-tags hybridgc`)

## Overview

`-tags hybridgc` provides an opt-in, non-moving, concurrent tri-color mark-sweep garbage collector for 64-bit Unix targets (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`), selecting HybridGC in place of the default BDWGC backend. Both backends clear finalizer argument references before parking. The default backend also scrubs conservative stack roots after invoking finalizers and processing cleanups, and hides cleanup target addresses using a full-width complement.

## Architecture

### 1. Segregated-Span Allocator & Per-Object `heapBits`
- **67 small size classes** (`8 B .. 32 KiB`) × 2 (`scan` / `noscan`) = **134 independent `MCentral` shards**, paired with lock-free per-thread `mcache` (`64`-bit `allocCache` shift fast path) and lazy sweep-on-allocate.
- **Large objects (`> 32 KiB`)** use whole `8 KiB` pages with a per-thread `PageCache`. Large scanned objects are explicitly zeroed. Pointer-free zeroed allocations become eligible for OS page zeroing at 128 KiB. Darwin uses `MADV_ZERO` where available and can probe residency with `mincore` before remapping anonymous pages. Linux uses `MADV_DONTNEED` for page-aligned ranges of at least 256 KiB. Other ranges use ordinary zeroing.
- **48-bit 2-level sparse radix arena map** (`L1[4096] -> L2[1024] -> Arena.spans[8192]`) provides O(1), lock-free interior-pointer resolution with precomputed reciprocal object-base lookup and `+1` trailing byte support for one-past-the-end pointers.
- **Per-object `heapBits` (`Span.ptr_bits`)**: 1 bit per 8-byte word (inline for 1-page spans, reusable extension buffer for multi-page scan spans; `NULL` for `noscan`), eliminating cross-thread metadata races and allowing mixed types in the same span.
- **Non-moving invariant**: object addresses remain stable for C FFI, `runtime.Pinner`, `runtime/cgo.Handle`, and conservative native stack/register scanning.

### 2. Thread Stopping, Shared `SIGURG` Dispatch & Stack Scanning
- **Cooperative fast path**: mutators check `fast_flags` / `stw_requested` at safepoints and slow paths; blocking runtime operations (`sync.Cond.Wait`, Darwin channel wait, timer wait, worker pool park, and arm64 plan9asm native-tail calls) enter `TH_BLOCKING` via a lock-free Dekker handshake so STW never waits on or signals blocked threads.
- **Shared `SIGURG` transport (`runtime/internal/stacktrace/_wrap/traceback_unix.c`)**: `traceback_unix.c` owns `sigaction(SIGURG, ...)` through `pthread_once` in an LLGo executable. Standalone C links use a weak registration stub and install their own signal handler. HybridGC registers `hgc_urgent_hook` through `llgo_traceback_set_gc_urgent_handler`, coexisting cleanly with Linux `AllThreadsSyscall`, `runtime.Stack(buf, true)`, and `os/signal` (`Notify`/`Ignore`/`Reset`) regardless of init order. HybridGC installs no `SIGUSR2` handler and never emits `SIGUSR2`.
- **Preserving application/external `SIGURG` during STW**: `hgc_urgent_hook` forwards non-GC signals unconditionally—external-process signals (`si_pid != getpid()`), Linux non-`SI_TKILL` signals (`kill(pid, SIGURG)` / `SI_USER`, `SI_QUEUE`, kernel OOB), and any `SIGURG` arriving when `th->gc_sig_pending == 0`—even while `stw_requested != 0` or while a thread is parked in `TH_SIG_STOPPED` (`sigsuspend` preserves blocked signals and unblocks only `SIGURG`).
- **Lock-free kernel signal traps**: `stop_the_world()` and `start_the_world()` signal mutators via `__pthread_kill(th->mach_port, SIGURG)` on Darwin and `syscall(SYS_tgkill, getpid(), th->os_tid, SIGURG)` on Linux, avoiding userspace `libpthread` locks (e.g. Darwin's `__pthread_list_lock`) so preempting a thread inside `pthread_kill` or `pthread_create` cannot deadlock STW.
- **Zero-malloc STW & unbounded OS stacks**: `WorkBuf`s are pre-warmed outside STW and unlinked specials are freed after `start_the_world()`; stack bounds `[stack_low, stack_high]` are queried directly from OS pthread APIs (no 16 MiB cap) alongside full `ucontext_t` register capture.

### 3. Compiler Write Barriers, Static Roots & Specials
- **Non-preemptible check-to-write bracket (`ssa/writebarrier.go`, `ssa/memory.go`, `ssa/datastruct.go`)**: wraps `[load @hgc_wb_enabled -> optional hybrid Yuasa/Dijkstra barrier -> actual store / aggregate init / atomicrmw xchg / cmpxchg / inline append memmove]` in TLS `@hgc_tls_state ({crit_depth, sig_pending})` bounded by zero-instruction compiler memory barriers (`asm sideeffect "", "~{memory}"`) with a cold `@llgo_hgc_wb_park()` exit check. Non-splittable insertions before terminators use `@llgo_hgc_wb_crit_enter()` / `_exit()`. Default BDWGC builds emit zero write-barrier IR.
- **Runtime fused bulk ops & fault recovery**: runtime pointer `memmove`/`memclr` (`llgo_hgc_memmove_ptr`, `llgo_hgc_memclr_ptr`) and atomic pointer helpers (`llgo_hgc_atomic_store_ptr`, `llgo_hgc_atomic_cas_ptr`) protect each check, barrier and write together. Bulk copies and clears release the critical section every 16 KiB and preserve overlap ordering. `PanicSignal` / `handleFault` call `recoverWriteBarrierCrit()` before unwinding so recovered `SIGSEGV`/`SIGBUS` nil-pointer store panics never leave `crit_depth > 0`.
- **Pointer-free global segregation (`ssa/gcroot_globals.go`)**: on Darwin, the compiler places pointer-free globals in dedicated Mach-O sections outside the root scan. On Linux the collector conservatively scans writable ELF load segments.
- **Dynamic shared-library root tracking (`dlopen`/`dlclose`)**: on Darwin, `_dyld_register_func_for_add_image`/`_dyld_register_func_for_remove_image` keep non-shared-cache image roots synchronized under a dedicated mutex before `dlclose()` unmaps segments; on Linux, live loaded ELF images are scanned dynamically inside `dl_iterate_phdr()` outside STW via a dedicated scanner thread paired with a cooperative waiter-help protocol (so synchronous `runtime.GC()` from inside a `dl_iterate_phdr` callback or `.so` constructor re-enters glibc's recursive loader lock on the caller thread without deadlocking, while `dlclose()` cannot unmap libraries mid-scan), with only permanent main-executable/self-image segments cached for `STW #2`.
- **Target enforcement (`internal/build/hybridgc.go`)**: compiler build entry validation and all runtime `//go:build` constraints share the exact `(darwin || linux) && (amd64 || arm64)` predicate and explicitly reject `-tags hybridgc` on unsupported targets or when combined with `nogc`/`baremetal`.
- **Go-spec 3-pass `STW #2` specials**: pre-finalizer `weak.Pointer` clearing (with concurrent resurrection barrier), topological `SetFinalizer` execution and resurrection, and non-resurrecting cancelable `runtime.AddCleanup`.

## Runtime tuning

- `HGC_WORKERS` selects 1–8 background mark workers. The default is one quarter of the available CPUs, clamped to 2–4.
- `HGC_PREEMPT_US` sets the cooperative grace period before signaling mutators. The default is 100 microseconds and the accepted range is 10–100,000. Invalid settings for either variable use the default.
- `GOGC` defaults to 100. `off` or a negative value disables automatic collection. The maximum percentage is 1,000,000.
- Set `HGC_PRINT_STATS=1` to print collector statistics on exit.

## Verification
- `go test ./ssa` runs `TestWriteBarrierLowering`. `go test ./internal/build ./internal/plan9asm` checks supported targets, tag precedence, runtime file selection and native assembly wrappers.
- Shared Go/LLGo regression suite: `go test ./test/hybridgc`, `llgo test ./test/hybridgc`, and `llgo test -O3 -lto=full -tags hybridgc ./test/hybridgc` (including controlled held-STW `SIGURG` delivery, `dlopen`/`dlclose` + forced GC root safety, nil-store fault recovery, and `runtime.Stack(all)` + `os/signal` coexistence) on Darwin `arm64`, Linux `arm64`, and Linux `amd64` with zero `libgc` linkage.
- Standard library suites & CI: opt-in `-tags=hybridgc` regressions (`./test/hybridgc`, `HGC_PREEMPT_US=10` in-STW `SIGURG` delivery, `./test/std/runtime`, and `./test/std/sync`) run inside the existing `ubuntu-latest` and `macos-latest` jobs. Linux arm64 and Darwin amd64 require separate runs.

## Follow-up Work (Stage 2.2)
- Exact sparse `abi.Type.GCData` allocation path and initialization write-barrier elision.
- Large-span `+1` trailing-byte page-billing ablation (preserving one-past-the-end liveness).
- Full Linux `amd64`/`arm64` stdlib/runtime matrix expansion.

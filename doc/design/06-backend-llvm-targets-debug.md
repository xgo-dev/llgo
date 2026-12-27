# Proposal 06: LLVM Backend Dual-Adapter Design, `plan9asm`, Linking, Wasm/Embedded & Debugging

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md), [05-runtime-sys-eh-cfence.md](./05-runtime-sys-eh-cfence.md)  
> **Pipeline Layer**: Backend, Assembly, Linking, Packaging & Debugging  
> **Packages**: `internal/backend/llvm`, `internal/llvmfmv`, `internal/objpcln`, `internal/plan9asm`, `internal/linker`, `internal/sizereport`, `internal/dwarfcompress`, `internal/crosscompile`, `internal/debugabi`, `internal/debuggers/*`, `internal/wasm*`, `internal/browser*`, `internal/gohex`, `internal/firmware`, `internal/flash`, `internal/monitor`, `target/` + `targets/`

---

## 1. Strict Backend Isolation Contract

`internal/backend` and `internal/backend/llvm` import **ONLY `internal/lir` and `target`** — zero visibility into `types`, `packages`, `internal/goir`, `internal/opt`, `internal/coro`, or `internal/lower`.

The exact backend contract (`Options`, `CompileOutput`, `Backend.CompileCGU(cgu *lir.CGU, opts Options)`) and target spec (`Spec`, `Caps`, `JSONTargetSpec`) are defined in:
- [internal/backend/backend.go](../../internal/backend/backend.go)
- [target/target.go](../../target/target.go)

`CompileCGU` accepts either a verified whole-package `*lir.CGU` (for small packages) or any independently verified Stage 7 shard `*lir.CGU` produced by `lir.ShardCGU` (honoring `LinkExternal + VisHidden` cross-shard intra-package symbols and co-located `LinkInternal` coroutine pairs).

---

## 2. Pure-Go Textual LLVM IR Backend & Future Adapter Options

Because all Go semantics and GC lowering finish in pure Go prior to `lir`, the LLVM backend is purely mechanical translation + LLVM optimization/object emission (including dynamic `lir.OpLLVMIntrinsic` resolution, `simd/archsimd` vectors, pure-Go LIR FMV via [internal/llvmfmv/fmv.go](../../internal/llvmfmv/fmv.go), and OS `TLSModel` emission for `//llgointernal:tls`).

- **Active Shipped Backend (`internal/backend/llvm`, `backendID = "llvm-ir"`, 0 LOC C++, 0 CGo)**: Emits portable textual LLVM IR (`.ll`) directly from frozen `*lir.CGU` ([backend.go](../../internal/backend/llvm/backend.go), `emit*.go`, `internal/backend/llvm/cabi`), compiling to `.o`/`.bc` via `clang` (`clang -cc1` fast path when available) while `EmitIR` succeeds with zero external binaries.
- **Planned Optional In-Process Adapters (Deferred Evaluation)**: The verified `backend.Backend` boundary (`Backend.ID()` + `Backend.Fingerprint()` in L3 keys) keeps room to benchmark an optional in-process Go C-API or thin C++ shim (`~2.5k–3.5k LOC` binary-wire emitter + `llvm::lto::LTO`) against the shipped pure-Go textual IR emitter without changing any upstream compiler package.

### 2.1 Calling-Convention & `ptr swiftself %tls` Register Pinning *(Implemented)*

Stage 6.4e ([swiftself_tls.go](../../internal/lower/swiftself_tls.go)), LIR (`ParamSwiftSelf`, `ParamNonNull`, `ParamSpec.DerefBytes`), and `internal/backend/llvm` ([cabi/plan.go](../../internal/backend/llvm/cabi/plan.go#L66), [emit_types.go](../../internal/backend/llvm/emit_types.go)) pass `&runtime.gTLS` in a register-pinned LLVM `swiftself` parameter across the unified Go ABI:
- **64-Bit Native Register Mapping**: On 64-bit native-TLS targets (`darwin/{arm64,amd64}`, `linux/{arm64,amd64}`, `windows/{arm64,amd64}`), every non-entry `CCGo` function carries a trailing `ptr swiftself nonnull dereferenceable(64) %tls` parameter binding directly to **ARM64 `x20`** and **AMD64 `r13`** (C-ABI callee-saved registers across Linux, macOS, and Windows). This requires zero C-call save/restore, zero private OS register offsets, and zero shifts to general/stack/sret arguments (full two-tier design in [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md#49-fast-gmptls-access-architecture-implemented)).
- **32-Bit, Wasm & Bare-Metal Preservation**: On 32-bit targets (`386`, `arm`, `riscv32`), WebAssembly (`wasip1/wasm`, `js/wasm`), and bare-metal targets without native OS TLS (`TargetSupportsSwiftSelfTLS == false`), the Go ABI stays completely untouched so `plan9asm`, Wasm `.functype` signatures, and static-global bare-metal TLS remain zero-overhead.
- **Legacy Retirement**: Darwin's `#3508` `preserve_mostcc` `__llgo.tls.cold.<sym>` helper has been retired so `emitTLSSymAddr` emits one uniform `@llvm.threadlocal.address.p0` lowering path across all platforms (only at C-to-Go / OS entry boundaries).

## 3. Plan 9 Assembly Integration (`internal/plan9asm`)

- Directly compiles unmodified GOROOT Plan 9 assembly (`crypto/aes`, `crypto/sha256`, `crypto/sha512`, `hash/crc32`, `math/big`, `internal/bytealg`, `runtime/sys` stubs) via pure-Go `github.com/xgo-dev/p9ir` (zero LLVM C++/CGo bindings, full `amd64`/`386`/`arm64`/`arm`/`wasm` ISA coverage including hardware crypto/SIMD/SVE/AVX-512/x87/LL-SC intrinsics) into per-file portable LLVM IR text (`.ll`), compiled directly by `backend.IRCompiler` (`internal/backend/llvm.Backend.CompileIR`).
- **ARM64 SHA256 `VMOV` State-Copy Preservation (`#3558`, [arm64_sha256.go](../../internal/plan9asm/arm64_sha256.go))**: Preserves Plan 9 vector backup copies (`VMOV V2.B16, V8.B16` feeding `@llvm.aarch64.crypto.sha256h2`) via a pure `readnone` register copy so LLVM's `mem2reg` + `TwoAddressInstructionPass` never inserts critical-path `mov.16b` stalls before `@llvm.aarch64.crypto.sha256h`.
- **AMD64 `VPERM2F128`/`VPERM2I128` Lane-Pair Fix (`#3562`, [amd64_vperm2.go](../../internal/plan9asm/amd64_vperm2.go))**: Rewrites `shufflevector <4 x i64>` lane-selection masks inside `VPERM2F128`/`VPERM2I128` blocks to select consecutive 64-bit lane pairs (`<2*lo, 2*lo+1, 2*hi, 2*hi+1>`) cleanly.
- Guarantees hardware-accelerated cryptography (`AES-GCM`, `SHA256`, `CRC32`) out of the box with zero GOROOT patches and full IEEE-754-2019 NaN-propagating `FMAX`/`FMIN` compliance.

---

## 4. Linking, C+Go Joint ThinLTO, WPD, Build Modes & Instrumentation

### 4.1 Fast Platform Direct Linking (`internal/linker`)
- **macOS (`darwin/{arm64,amd64}`)**: Invokes `/usr/bin/ld` directly with cached macOS SDK path (skipping both `clang` driver overhead and `xcrun` subprocesses) and automatically links extracted `-framework <Name>` entries from `//go:cgo_import_dynamic`, falling back to `clang` only when sanitizers/PGO require clang runtime archives.
- **Linux (`amd64`, `arm64`, glibc & musl)**: Prefers `mold` when available (falling back to `ld.lld` and system linkers), uses `--gc-sections` by default, enables `--icf=safe` with `ld.lld` in optimized builds (skipping ICF on `-O0` `FastLink` builds for faster incremental links), and keeps `-z pack-relative-relocs` opt-in via target or user linker flags.
- **Windows (`amd64`, `arm64`, `386`)**: Uses `lld-link` with COFF COMDAT deduplication, `/OPT:REF,ICF` in optimized builds (`/OPT:NOICF` on `-O0` `FastLink` builds), and automatic **`@response.rsp` response files** to avoid Windows's 32 KiB `CreateProcess` command-line length limit on large package graphs.
- **Explicit `CRTMode` & `WindowsCRT` Contracts (`build`, `target`, `internal/linker`)**:
  - Supports `CRTAuto`, `CRTSystem`, `CRTNone`, and `CRTHostOwned` via `build.Config.CRTMode` and target JSON `"crt-mode"`, plus Windows `/MT` (`static`) vs `/MD` (`dynamic`) via `build.Config.WindowsCRT` and target JSON `"windows-crt"`.
  - Enforces compile/link-time CRT invariants: `CRTNone` rejects CGo, desktop sibling C/C++/ObjC sources, external C libraries/libc flags, `@response` files, `--just-symbols`, and non-embedded `-T`/`--script` flags (while permitting bare-metal/embedded sibling `.c` board-init sources, `.S` startup assembly, and board linker scripts); Linux `CRTSystem` refuses bare `ld.lld`/`mold` invocations lacking CRT startup objects (`crt1.o`/`Scrt1.o`); Windows rejects mixed `/MT`+`/MD` libraries and gates only MSVC CRT libs under `CRTNone` while keeping Win32 OS import libs (`kernel32.lib`, `bcrypt.lib`) and emitting `/ENTRY:main` for `CRTNone` executables unless overridden; WASI `CRTSystem` links `crt1-command.o` (exe) or `crt1-reactor.o` + `--entry=_initialize` (`c-shared`/`plugin`) + `-lc` from `Tools.SDKPath`; embedded board presets with `Target.Libc` (e.g. `picolibc`, `newlib-esp32`) auto-resolve to `CRTSystem` while zero-libc presets resolve to `CRTNone`.
- **Static Archive Unwind-Fence Analysis**: Runs pure-Go `ar`/Mach-O/ELF inspection (Proposal `05`) only when external `.a`/`.o` archives appear in link inputs (0 ms/0 B on pure-Go builds).

### 4.2 C/C++/Go Joint ThinLTO (`-lto=thin|full`) & Guarded WPD
- Compiles Go CGUs and companion CGo/C/C++ (`.c`/`.cc`/`.cpp`/`.mm`) files to LLVM bitcode with **aligned target-cpu / target-features** so LLVM's in-process `llvm::lto::LTO` (or `ld64`/`ld.lld` ThinLTO) inlines C/C++ functions directly into hot Go loops (~1.7 ns/call, matching `clang -O2`).
- Supports `-lto=thin` (default when `-lto` is passed, with persistent `-Wl,-cache_path_lto` / `--thinlto-cache-dir` / `llvm::localCache` disk caching) and `-lto=full` (with optional `-lto-pass-plugin <so>`).
- **Inline & Cold-Function Attributes**: `lir.FuncAttr` separates soft `AttrInlineHint` (applied to `LinkAvailableExternally` cross-package helpers and stripped on blocking external calls) from `AttrAlwaysInline`, while medium package `init()` functions use `AttrCold | AttrOptSize | AttrNoInline` to keep cold compile times and binary size tight.
- **Guarded Whole-Program Devirtualization (WPD)**: Single-source-of-truth ownership avoids maintaining two parallel target tables across stages: in non-LTO builds, Stage 4 lowers guarded 1–2 target calls into explicit **GoIR** branches with indirect fallback (`if fnPtr == @target { call @target } else { indirect }`, weighted 2000:1 / 2000:1000), which Stage 6 lowers monotonically to LIR control flow so backends need no extra CGU WPD table; under Phase 2 ThinLTO, cross-module WPD attaches call-site metadata strictly to remaining indirect calls while honoring `IsSharedStdPkg` opt-outs and remaining 100% sound under dynamic `reflect` itabs.

### 4.3 Build Modes, Sanitizers, Coverage & PGO
- **Build Modes & Host-Owned Library Startup (`internal/dag/entry_c_init.go`)**: `-buildmode=exe` (default), `-buildmode=c-archive`, `-buildmode=c-shared`, and Go `plugin` shared objects. Host-owned and library builds (`c-archive`, `c-shared`, `plugin`, or `CRTHostOwned`) never emit C `main`; instead they synthesize `llgo.entry.cinit` exporting an idempotent, reentrancy-safe `llgo_rt_ensure_init()` (atomic state `0->1->2` with TLS reentrancy guard and target CPU spin-pause hint) registered in `@llvm.global_ctors` on Unix, Wasm, and Windows `c-archive` (omitted on Windows `c-shared`/`plugin` DLLs to avoid `DllMain` OS loader-lock hazards, where host consumers call `llgo_rt_ensure_init()` explicitly before invoking exported Go functions), with automatic ELF `-fPIC` codegen.
- **Sanitizers**: `-race` (per-function LLVM ThreadSanitizer `sanitize_thread`, atomic runtime/stdlib lowering including provenance-gated monotonic loads for stdlib `internal/sync.Mutex` spin-reads, and `llgo_sanitizer` Linux `pthread_create` worker registration; LLGo does not set Go's `race` build tag) and `-asan` (LLVM AddressSanitizer), mutually exclusive and seamlessly pairable with `-coro=pthread` or `-coro=stackless`.
- **Pure-Go LIR Function Multi-Versioning (`#3549`, [internal/llvmfmv/fmv.go](../../internal/llvmfmv/fmv.go))**: Detects runtime CPU feature guards (`simd/archsimd.X86.*` and `ARM64.*`), clones feature-specialized `noinline` variants tagged with LLVM `target-features` (`+avx2`, `+avx512*`, `+vpclmulqdq`, `+vbmi2`, `+pmull`, etc.), outlines isolated feature-requiring intrinsics, and synthesizes baseline-safe dispatchers directly on frozen `*lir.CGU` before LLVM IR emission with zero LLVM CGo deps.
- **Coverage & Dual Orthogonal PGO (Current Status)**:
  - **Implemented**: `-trimpath`, `-llvmpgo=off|generate|<indexed.profdata>` (LLVM IR PGO instrumentation & indexed profile consumption), `-lto=thin|full`, `-race`, `-asan`, and `-buildmode=exe|c-archive|c-shared|plugin`;
  - **Planned Follow-Ups**: `-cover` (`-covermode=set|count|atomic`, `-coverpkg`, `GOCOVERDIR`) and `-pgo=auto|off|<cpu.pprof>` (Go CPU pprof profile-guided inlining; currently explicitly rejected by `cmd/llgo` validation until wired). Both `-pgo` and `-llvmpgo` are designed to remain orthogonal.

---

## 5. Cross-Platform Targets: Wasm & Embedded MCU

All cross-targets share the **exact same Go-first `internal/runtime/overlay` + swappable `internal/runtime/gc`** — zero per-platform duplicate C runtime trees.

### 5.1 WebAssembly — Four Orthogonal Zero-Asyncify Profiles & `wasmpack`
Powered by Stage 5 `stackless` coroutines (eliminating Binaryen Asyncify completely) and `gc=linear`, preserving **`wasm-profile`** (ABI profile, e.g., `wasi`, `j32`, `j64`) and **`wasm-provider`** (host runtime provider, e.g., `wasi`, `gojs`, `emscripten`) as **independent inherited fields** in [target/target.go](../../target/target.go) so custom targets retain their selected linker and worker host configuration:
1. **`wasi` (`wasip1/wasm`, provider `wasi`)**: Standard WASI Preview 1 + extended syscalls, linked with `wasm-ld --gc-sections`, supporting `//go:wasmimport` and `//go:wasmexport` (~1.9–14 KB stripped binaries).
2. **`gojs` (`js/wasm`, profile `j32` + provider `gojs`, Zero-`emcc` / Zero-Binaryen)**: Lightweight standalone JS glue runtime (~11.8 KB vs. >1.8 MB in Stock Go) with a zero-dependency Node.js/browser host runner that refreshes `exports.memory.buffer` views automatically across `memory.grow`.
3. **`emscripten` (profile `j32` + provider `emscripten`)**: Full Emscripten browser/C-interop integration.
4. **`emscripten-memory64` (profile `j64` + provider `emscripten`)**: 64-bit WebAssembly `memory64` profile.
- **Pure-Go Wasm Packaging, Workers & Debugging Core (`#3538`, `#3547`)**:
  - `-pclntab=embedded|external|none`, `-pclntab-load=lazy` (extended policies `required`/`background`/`none` planned);
  - Pure-Go [internal/wasmworkers](../../internal/wasmworkers/artifacts.go) (`#3538`: worker preloads, browser virtual FS snapshots, custom-section stripping) and [internal/wasmdebug](../../internal/wasmdebug/wasmdebug.go) / [internal/browserdebug](../../internal/browserdebug/builder.go) / [internal/wasmdecoder](../../internal/wasmdecoder/assets.go) / [internal/wasidebug](../../internal/wasidebug/wasidebug.go) / [internal/browser](../../internal/browser/browser.go) (`#3547`: DWARF/runtime layout v3 inspection, WASI `wasmtime` adapter, local browser debug server) are **landed and tested as pure-Go core packages**; wiring them into `cmd/llgo` flags/subcommands remains a CLI integration follow-up.

### 5.2 Embedded Microcontrollers (`target/presets.go`, `targets/*.json`, Pure-Go Firmware, Flash & Monitor)
Defaults to single-goroutine `-scheduler=none` (`sched_baremetal.go`) and monotonic bump `-gc=none` (`alloc_bump.go` bounded by `extern_weak` `__heap_start..__heap_end` with 4 KiB static SRAM fallback), with opt-in `-scheduler=cooperative` (`stackless`) and `-gc=compact`/`tiny`:
- **Built-in Bare-Metal Presets & Native Bare-Metal Targets**: ARM Cortex-M (`cortex-m0`/`thumbv6m-none-eabi`, `cortex-m3`/`thumbv7m-none-eabi`, `cortex-m4`/`thumbv7em-none-eabi`, `cortex-m4f`/`thumbv7em-none-eabihf`), RISC-V (`riscv32-none`, `esp32c3-none`, `riscv64-none`), and AArch64 (`aarch64-none-elf`), plus `-mcpu`/`-mattr`/`-T <script.ld>` CLI overrides compiled via upstream LLVM (`-ffunction-sections -fdata-sections`) and linked with `ld.lld --gc-sections`.
- **Embedded MMIO, Sibling Native Startup & Board Hooks**: Supports `runtime/volatile.Register*.{Load,Store}` (plus `.{Get,Set}` aliases), sibling `.c`/`.S` startup/ISR/section code, static flash relocation tables, and runtime `//llgointernal:weak` board hooks (`llgo_baremetal_write`, `llgo_baremetal_abort`, `llgo_baremetal_nanotime`, `llgo_baremetal_sleep_ns`, plus weak `memcpy`/`memmove`/`memset`/`__aeabi_*`).
- **Xtensa IR Handoff & Cross-Compile Toolchain Manager (`#3541`)**: Pure-Go [internal/crosscompile](../../internal/crosscompile/crosscompile.go) (with `compile`, `compile/libc`, `compile/rtlib`) implements automated SDK/sysroot caching (macOS SDK, Linux sysroot, Windows toolchain, `picolibc`, `newlib-esp32`, `compiler-rt`, ESP bundle & QEMU pins); full driver/CLI integration and end-to-end Xtensa (`esp-clang`) CI gates remain follow-ups.
- **Board Configuration Compatibility**: Full compatibility with `xgo-dev/llgo/targets/*.json` (213 presets) and TinyGo multi-inheritance (`inherits`) board JSON specs (`{root}` token expansion, `extra-files` such as RP2040 boot2 `.S`, `rp2040-boot-patch`, `default-stack-size`, `emulator`).
- **Pure-Go Firmware, Flashing & Serial Monitor Core Packages (`#3538`, `#3546` — Core Landed, CLI Wiring Follow-Up)**:
  - [internal/gohex](../../internal/gohex/gohex.go) + [internal/firmware](../../internal/firmware/firmware.go): pure-Go emitters for raw `.bin`, Intel `.hex`, `.uf2` (with family ID), RP2040 boot2 checksum patching, 4 MiB ESP32 `0xE9` + SHA-256 bootable flash `.img`, and Nordic DFU `.zip` (init packet + CRC16-CCITT);
  - [internal/flash](../../internal/flash/flash.go): pure-Go board flashing supporting `command` templates, `openocd` (SWD/JTAG), `msd` (USB Mass Storage auto-copy), `bmp` (Black Magic Probe via GDB), and 1200-bps serial bootloader touch reset;
  - [internal/monitor](../../internal/monitor/monitor.go): pure-Go serial monitor (Darwin/Linux/Windows TTY) with live `.llgo_pcln` / ELF panic address symbolization.

---

## 6. Unified Debugging, Binary Size & Inspection Ecosystem
- **Full DWARF v5 (`internal/lower/dwarfgen`) & Pure-Go DWARF Compression / Size Report (`#3540`)**: Accurate line tables, `InlTree` inline call stacks, and coroutine frame variable mapping (`DW_OP_plus_uconst` relative to frame pointer), attached strictly on Layer-2 `lir` via [internal/lower/dwarfgen/dwarfgen.go](../../internal/lower/dwarfgen/dwarfgen.go). Pure-Go [internal/dwarfcompress](../../internal/dwarfcompress/compress.go) (ELF/Mach-O/PE DWARF compression) and [internal/sizereport](../../internal/sizereport/size_report.go) (ELF/Mach-O/PE/Wasm size breakdown) are landed as core packages awaiting CLI wiring.
- **Compact `.llgo_pcln` v2 & Post-Mortem Symbolization (`#3542`, `#3553`)**: Deduplicated embedded `.llgo_pcln` v2 ([internal/objpcln/compact_encode.go](../../internal/objpcln/compact_encode.go)), optional external `.pcln` files (`-pclntab=external`), and wired `llgo tool symbolize` ([cmd/llgo/tool_symbolize.go](../../cmd/llgo/tool_symbolize.go)).
- **Debugger ABI v3 & Pure-Go Native/Wasm Debuggers (`#3544`, `#3547`, `#3548` — Core Landed, CLI Wiring Follow-Up)**:
  - [internal/debugabi](../../internal/debugabi/schema.go) defines schema v1 and **runtime layout v3** (Go 1.24+ SwissMap `internal/runtime/maps.Map`, `runtime.rtChan`, `232 B` 64-bit / `164 B` 32-bit stackless `runtime.g` updated in `#3548` for `g.timer`, and `runtime.rtAllGPtr`/`runtime.rtAllGLen`);
  - [internal/debuggers/gdb](../../internal/debuggers/gdb/gdb.go), [internal/debuggers/lldb](../../internal/debuggers/lldb/lldb.go) (embedded Python plugins providing `goroutines`, `go-bt`, and Go pretty-printers), and [internal/debuggers/session](../../internal/debuggers/session/session.go) (native + remote debug session controller) alongside `internal/wasmdebug` / `internal/browserdebug` / `internal/wasidebug` / `internal/browser` are implemented and unit-tested; wiring the top-level `llgo debug` / `llgo gdb` / `llgo lldb` CLI subcommands remains a follow-up.

# Proposal 06: LLVM Backend Dual-Adapter Design, `plan9asm`, Linking, Wasm/Embedded & Debugging

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md), [05-runtime-sys-eh-cfence.md](./05-runtime-sys-eh-cfence.md)  
> **Pipeline Stage**: Stage 7  
> **Packages**: `internal/backend/llvm`, `internal/plan9asm`, `internal/linker`, `target/` + `targets/`

---

## 1. Strict Backend Isolation Contract

`internal/backend` and `internal/backend/llvm` import **ONLY `internal/lir` and `target`** — zero visibility into `types`, `packages`, `internal/goir`, `internal/opt`, `internal/coro`, or `internal/lower`.

The exact backend contract (`Options`, `CompileOutput`, `Backend.CompileCGU(cgu *lir.CGU, opts Options)`) and target spec (`Spec`, `Caps`, `JSONTargetSpec`) are defined in:
- [internal/backend/backend.go](../../internal/backend/backend.go)
- [target/target.go](../../target/target.go)

`CompileCGU` accepts either a verified whole-package `*lir.CGU` (for small packages) or any independently verified Stage 7 shard `*lir.CGU` produced by `lir.ShardCGU` (honoring `LinkExternal + VisHidden` cross-shard intra-package symbols and co-located `LinkInternal` coroutine pairs).

---

## 2. Dual LLVM Backend Adapters (Side-by-Side Evaluation)

Because all Go semantics and GC lowering finish in pure Go prior to `lir`, the LLVM backend is purely mechanical translation + LLVM PassManager invocation (including dynamic `lir.OpLLVMIntrinsic` resolution via `llvm::Intrinsic::lookupIntrinsicID` and IIT `immarg` validation, plus OS `TLSModel` emission for `//llgointernal:tls`). We retain **two interchangeable implementations** behind `backend.Backend` so Phase 2 can select the default using measured data rather than assumptions:

| Dimension | Adapter A: Pure-Go LLVM Bindings (`xgo-dev/llvm` / C-API) | Adapter B: Thin C++ Shim (~3k LOC + Binary Wire) |
|---|---|---|
| **In-Repo C++** | **0 LOC** (pure Go calling LLVM C-API) | **~2.5k–3.5k LOC** (strictly forbidden from hosting any Go semantic or GC passes!) |
| **CGo Call Granularity** | One CGo call per LLVM IR instruction/value | **1 CGo call per CGU** (serializes `lir.CGU` into a compact zero-copy binary wire buffer) |
| **LLVM Feature Reach** | Constrained by what LLVM C-API exposes (DWARF `InlTree`, in-process `llvm::lto::LTO`, Guarded WPD pass, fine-grained PassManager tuning may need small upstream C-API additions) | Direct access to LLVM 22/23 C++ PassManager, `llvm::lto::LTO` + `localCache`, full DWARF metadata (`DW_OP_plus_uconst`, `InlTree`), Guarded WPD |
| **Evaluation Criteria** | Cold/warm compile speed on `net/http` & large repos, peak compiler RSS, generated code quality, ThinLTO latency, maintenance cost across LLVM major upgrades | Same benchmark matrix |

---

Both adapters expose a stable `Backend.ID()` and implementation/ABI `Fingerprint()`. These join the codegen configuration, CGU content, and package slice digest in the L3 key. The backend fingerprint covers its wire format, emitter build and ABI revisions. Toolchain, target and output options remain explicit configuration inputs. Phase 1–3 cover LLVM code generation. The LIR interface also permits a later backend to emit compatible objects with distinct cache identities.

### 2.1 Calling-Convention & `ptr swiftself %tls` Register Pinning *(Implemented)*

Stage 6.4e ([swiftself_tls.go](../../internal/lower/swiftself_tls.go)), LIR (`ParamSwiftSelf`, `ParamNonNull`, `ParamSpec.DerefBytes`), and `internal/backend/llvm` ([cabi/plan.go](../../internal/backend/llvm/cabi/plan.go#L66), [emit_types.go](../../internal/backend/llvm/emit_types.go)) pass `&runtime.gTLS` in a register-pinned LLVM `swiftself` parameter across the unified Go ABI:
- **64-Bit Native Register Mapping**: On 64-bit native-TLS targets (`darwin/{arm64,amd64}`, `linux/{arm64,amd64}`, `windows/{arm64,amd64}`), every non-entry `CCGo` function carries a trailing `ptr swiftself nonnull dereferenceable(64) %tls` parameter binding directly to **ARM64 `x20`** and **AMD64 `r13`** (C-ABI callee-saved registers across Linux, macOS, and Windows). This requires zero C-call save/restore, zero private OS register offsets, and zero shifts to general/stack/sret arguments (full two-tier design in [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md#49-fast-gmptls-access-architecture-implemented)).
- **32-Bit, Wasm & Bare-Metal Preservation**: On 32-bit targets (`386`, `arm`, `riscv32`), WebAssembly (`wasip1/wasm`, `js/wasm`), and bare-metal targets without native OS TLS (`TargetSupportsSwiftSelfTLS == false`), the Go ABI stays completely untouched so `plan9asm`, Wasm `.functype` signatures, and static-global bare-metal TLS remain zero-overhead.
- **Legacy Retirement**: Darwin's `#3508` `preserve_mostcc` `__llgo.tls.cold.<sym>` helper has been retired so `emitTLSSymAddr` emits one uniform `@llvm.threadlocal.address.p0` lowering path across all platforms (only at C-to-Go / OS entry boundaries).

## 3. Plan 9 Assembly Integration (`internal/plan9asm`)

- Directly compiles unmodified GOROOT Plan 9 assembly (`crypto/aes`, `crypto/sha256`, `crypto/sha512`, `hash/crc32`, `math/big`, `internal/bytealg`, `runtime/sys` stubs) via pure-Go `github.com/xgo-dev/p9ir` (zero LLVM C++/CGo bindings, full `amd64`/`386`/`arm64`/`arm`/`wasm` ISA coverage including hardware crypto/SIMD/SVE/AVX-512/x87/LL-SC intrinsics) into per-file portable LLVM IR text (`.ll`), compiled directly by Stage 7 `backend.IRCompiler` (`internal/backend/llvm.Backend.CompileIR`).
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
- **Coverage & Dual Orthogonal PGO (Preserving Existing CLI Contract)**:
  - `-cover` (`-covermode=set|count|atomic`, `-coverpkg`, `GOCOVERDIR`) and `-trimpath`;
  - **Go pprof PGO (`-pgo=auto|off|<cpu.pprof>`, honoring `default.pgo`)**: Feeds Stage 4 Go profile-guided inlining (`build.Config.PGOProfile` → `internal/inline`), matching Go's standard `-pgo` semantics;
  - **LLVM IR PGO (`-llvmpgo=off|generate|<indexed.profdata>`)**: Feeds Stage 7 LLVM backend IR instrumentation and indexed profile consumption (`build.Config.LLVMPGO` → `backend.Options.LLVMPGO`). Both `-pgo` and `-llvmpgo` are orthogonal and may be enabled simultaneously.

---

## 5. Cross-Platform Targets: Wasm & Embedded MCU

All cross-targets share the **exact same Go-first `internal/runtime/overlay` + swappable `internal/runtime/gc`** — zero per-platform duplicate C runtime trees.

### 5.1 WebAssembly — Four Orthogonal Zero-Asyncify Profiles & `wasmpack`
Powered by Stage 5 `stackless` coroutines (eliminating Binaryen Asyncify completely) and `gc=linear`, preserving **`wasm-profile`** (ABI profile, e.g., `wasi`, `j32`, `j64`) and **`wasm-provider`** (host runtime provider, e.g., `wasi`, `gojs`, `emscripten`) as **independent inherited fields** in [target/target.go](../../target/target.go) so custom targets retain their selected linker and worker host configuration:
1. **`wasi` (`wasip1/wasm`, provider `wasi`)**: Standard WASI Preview 1 + extended syscalls, linked with `wasm-ld --gc-sections`, supporting `//go:wasmimport` and `//go:wasmexport` (~1.9–14 KB stripped binaries).
2. **`gojs` (`js/wasm`, profile `j32` + provider `gojs`, Zero-`emcc` / Zero-Binaryen)**: Lightweight standalone JS glue runtime (~11.8 KB vs. >1.8 MB in Stock Go) with a zero-dependency Node.js/browser host runner that refreshes `exports.memory.buffer` views automatically across `memory.grow`.
3. **`emscripten` (profile `j32` + provider `emscripten`)**: Full Emscripten browser/C-interop integration.
4. **`emscripten-memory64` (profile `j64` + provider `emscripten`)**: 64-bit WebAssembly `memory64` profile.
- **Pure-Go `wasmpack` Post-Processing & Debugging Controls**:
  - `-pclntab=embedded|external|none`, `-pclntab-load=lazy|required|background|none`, `-wasm-strip=none|debug|all`, `-debug-artifact=embedded|external|host|none`;
  - Pure-Go Wasm custom-section manipulation (`build_id`, `external_debug_info` verification, `sourceMappingURL`, external DWARF sidecar + **SourceMap v3** generation compatible with Chrome DevTools and `wasmtime`).

### 5.2 Embedded Microcontrollers (`target/presets.go`, `targets/*.json`, Pure-Go Firmware & Flash)
Defaults to single-goroutine `-scheduler=none` (`sched_baremetal.go`) and monotonic bump `-gc=none` (`alloc_bump.go` bounded by `extern_weak` `__heap_start..__heap_end` with 4 KiB static SRAM fallback), with opt-in `-scheduler=cooperative` (`stackless`) and `-gc=compact`/`tiny`:
- **Built-in Bare-Metal Presets & Layer-1 Native Targets**: ARM Cortex-M (`cortex-m0`/`thumbv6m-none-eabi`, `cortex-m3`/`thumbv7m-none-eabi`, `cortex-m4`/`thumbv7em-none-eabi`, `cortex-m4f`/`thumbv7em-none-eabihf`), RISC-V (`riscv32-none`, `esp32c3-none`, `riscv64-none`), and AArch64 (`aarch64-none-elf`), plus `-mcpu`/`-mattr`/`-T <script.ld>` CLI overrides compiled via upstream LLVM (`-ffunction-sections -fdata-sections`) and linked with `ld.lld --gc-sections`.
- **Embedded MMIO, Sibling Native Startup & Board Hooks**: Supports `runtime/volatile.Register*.{Load,Store}` (plus `.{Get,Set}` aliases), sibling `.c`/`.S` startup/ISR/section code, static flash relocation tables, and runtime `//llgointernal:weak` board hooks (`llgo_baremetal_write`, `llgo_baremetal_abort`, `llgo_baremetal_nanotime`, `llgo_baremetal_sleep_ns`, plus weak `memcpy`/`memmove`/`memset`/`__aeabi_*`).
- **Layer-2 Xtensa IR Handoff**: ESP32 / ESP32-S3 (`xtensa-esp32-elf`) emit clean LLVM IR handed off to `esp-clang` (`LLGO_ESP_CLANG`).
- **Board Configuration Compatibility**: Full compatibility with `xgo-dev/llgo/targets/*.json` and TinyGo multi-inheritance (`inherits`) board JSON specs (`{root}` token expansion, `extra-files` such as RP2040 boot stage2 `.S`, `rp2040-boot-patch`, `default-stack-size`, `emulator`).
- **Pure-Go Firmware Packaging**: Built-in emitters for `-obin` (raw `.bin`), `-ohex` (Intel `.hex`), `-ouf2` (`.uf2` with family ID), `-oimg` (4 MiB ESP32 `0xE9` + SHA-256 bootable flash image), and `-ozip` (Nordic DFU `.zip` with legacy init packet + CRC16-CCITT).
- **Pure-Go Board Flashing, Emulation & Live Serial Symbolization**:
  - `llgo flash`: supports `command` (template `{bin}`, `{hex}`, `{uf2}`, `{elf}`, `{zip}`, `{port}`, `{root}`), `openocd` (SWD/JTAG), `msd` (USB Mass Storage bootloader auto-copy), and `bmp` (Black Magic Probe via GDB), plus **1200-bps serial bootloader touch reset (`flash-1200-bps-reset`)**;
  - `-emulator`: runs embedded ELF directly inside the target's configured QEMU emulator;
  - `llgo monitor`: attaches to serial port (`-port`, `-baudrate`) and **symbolizes device panic addresses live** against the ELF/DWARF image.

---

## 6. Unified Debugging & Binary Inspection Ecosystem
- **Full DWARF v5 (`internal/dwarfgen`)**: Accurate line tables, `InlTree` inline call stacks, and coroutine frame variable mapping (`DW_OP_plus_uconst` relative to frame pointer), attached strictly on Layer-2 `lir` via [internal/dwarfgen/dwarfgen.go](../../internal/dwarfgen/dwarfgen.go).
- **External `.pcln` & Stripped Binaries**: Optional detached `.pcln` symbol files for minimal production binaries with post-mortem symbolization (`llgo tool symbolize`).
- **Unified `llgo debug` Command (4 Debug Backends)**:
  - Builds with DWARF and auto-dispatches across **Native** (`lldb` 18+ / Apple LLDB or GNU `gdb` 12+ with embedded Python `llgo_debug_plugin.py` providing `goroutines`, `go-bt`, and Go `string`/`slice`/`map`/`iface` pretty-printers), **Embedded** (OpenOCD + GDB remote), **WASI** (`wasmtime` DWARF), and **Browser** (built-in local HTTP server + SourceMap v3 / external DWARF DevTools session), alongside direct `llgo gdb` and `llgo lldb` subcommands.

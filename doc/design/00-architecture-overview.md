# Proposal 00: LLGo NewGen (`dev`) Architecture Overview & Public API Boundaries

> **Status**: Draft (Umbrella Specification)  
> **Target Branch**: `xgo-dev/llgo` `dev`  
> **Baseline Spec**: [xgo-dev/llgo#3337 (LLGo NewGen Spec)](https://github.com/xgo-dev/llgo/issues/3337)  
> **Minimum Target GOROOT**: **Go 1.24+** (zero GOROOT source patches; covers Go 1.24–1.27+)

---

## 1. Purpose & Proposal Index

This document defines the top-level architecture, non-negotiable invariants, 7-package public API surface, and delivery milestones for the next-generation `xgo-dev/llgo` implementation on branch `dev`. Detailed designs—including concrete Go type/IR definitions for review—live in seven orthogonal child proposals:

| # | Document | Layer / Subsystem | Depends On |
|---|---|---|---|
| **00** | [00-architecture-overview.md](./00-architecture-overview.md) | Umbrella architecture, zero-backtracking invariants, 7 public packages, milestones | — |
| **01** | [01-frontend-directives-cgo.md](./01-frontend-directives-cgo.md) | Stage 1 Frontend: stdlib `go/ast`+`go/parser`+`go/types`, public `directive`/`types`/`packages` Go API definitions, `#3337`, zero-overhead CGo | 00 |
| **02** | [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md) | Stages 2–4 & 6: `ssa`, `goir`, `ipa` (`ProgramFacts`), and `lir` concrete Go type/op definitions, single-pass `opt`, monotonic `lower`, slim `FuncSpec` | 01 |
| **03** | [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md) | Stage 5 Pluggable concurrency (`stackless`/`stackful`/`pthread`), `coro` IR/frame definitions, `iter.Pull`, `cframe`, work-stealing `G/M/P` safeguards | 02 |
| **04** | [04-precise-gc.md](./04-precise-gc.md) | Standalone testable `internal/runtime/gc` (`precise`/`linear`/`tiny`/`nogc`, optional `bdwgc` & `arena`, RC analysis), `GCModeCaps`, `GOMEMLIMIT`, scavenger, `unique`/`weak`, Poisson `mprof`, `dstack` | 02, 03 |
| **05** | [05-runtime-sys-eh-cfence.md](./05-runtime-sys-eh-cfence.md) | Minimal 3-package overlay, Go-first zero-libc `sys`, zero-`libffi` `reflect.Call`/`MakeFunc`, DWARF EH, per-site `CFence`, `Stack(all=true)`, `GODEBUG`, `fips140`, O(1) `.pcln`/`InlTree`/`pprof`/`trace` | 01–04 |
| **06** | [06-backend-llvm-targets-debug.md](./06-backend-llvm-targets-debug.md) | Stage 7 Dual LLVM adapters (Go bindings vs. thin C++ shim), `plan9asm`, linking, ThinLTO/WPD, Wasm 4 profiles & `wasmpack`, Embedded firmware/flash, unified `llgo debug`/GDB/LLDB | 02, 05 |
| **07** | [07-build-dag-cache-toolchain.md](./07-build-dag-cache-toolchain.md) | Public `toolchain`, `packages.LoadGraph` streaming DAG, `build`, 4-layer Early-Cutoff cache, deterministic CGU sharding, full Go CLI parity, `-debug-trace`, release packaging | 01–06 |

---

## 2. Non-Negotiable Architectural Red Lines

> **Design & Compatibility Priority Hierarchy**: Whenever architectural or implementation trade-offs arise, NewGen strictly follows this priority order:
> 1. **Go Language Specification Compatibility** — observable Go language semantics, ABI/layout, `unsafe`/`reflect`, `-ldflags -X`, and standard library behavior take absolute precedence;
> 2. **Maximum Reuse of Unmodified Go Runtime & Standard Library (`GOROOT`) Code** — zero GOROOT source patches; reuse unmodified GOROOT standard library packages and pure-Go `runtime` code wherever possible before writing custom replacements;
> 3. **Proven `llgo2` Optimizations & Engineering Lessons** — adopt validated compile-time, runtime, binary-size, and memory optimizations only where they preserve priorities 1 and 2.

1. **Strictly Forward-Only Cross-Stage Pipeline, Explicit IR Ownership & Automated Boundary Enforcement**:
   - Every stage consumes a **frozen, read-only snapshot** from the preceding stage and emits a canonical, strictly lower-level artifact (`types.Package` → `Canonical goir.Package` → `ipa.ProgramFacts` → `Mid-End (Stage 4 opt → Stage 5 coro) Coro goir.Package` → `lir.CGU` → `Object`). **Mid-End Stage 4→5 Exception**: within the unified mid-end pipeline owned by `internal/dag`, Stage 4 (`opt.RunOn`) and Stage 5 (`coro.LowerInto`) share a single mutable working `*goir.Package` derived from the frozen Stage 2 `Canonical goir.Package` so `Opt goir.Package` is an intra-mid-end handoff state rather than a separately frozen snapshot (standalone frozen-in/fresh-out `opt.Run` and `coro.Lower` remain available for isolated unit/formal tests).
   - **Cross-Stage vs. Intra-Stage Rules**: Cross-stage flow is strictly one-way (`lower` never calls back into `opt` or `coro`). In the unified mid-end pipeline, `internal/dag` derives **one** mutable working package at Stage 4 entry (`work := canonical.Derive()`, which automatically freezes `canonical`, retains unmodified functions zero-clone, and isolates package tables), invokes `opt.RunOn(work, ...)` followed by the Stage 4 op-dialect check (and full `work.Verify()` between passes when `-d=checkir` is set), invokes `coro.LowerInto(work, ...)`, and calls `work.Freeze()` **once** on Stage 5 exit before handing the frozen `Coro goir.Package` to Stage 6. Frozen packages never expose raw writable backing slices (`Func.Blocks()` is omitted) and return immutable value handles for `goir.Type`, `goir.Func`, `goir.Block`, `goir.Value`, and `lir.PhysType`.
   - **Mechanical Layer-Boundary Enforcement (`internal/arch_test.go`)**: Because `go build` only rejects import cycles and does not forbid illegal acyclic layer skips (such as `internal/lower` importing `internal/opt`, `internal/lower/liveness` importing `internal/goir`, or `internal/opt/escape` importing `internal/coro`), [internal/arch_test.go](../../internal/arch_test.go) parses imports across all production Go packages in `go test` and fails CI on any unlisted package, disallowed edge, or LLVM transitive import in public packages.
   - **Go Compiler (`cmd/compile`) Alignment & Coding Conventions**:
     - **Package & File Structure**: Internal packages and files mirror `cmd/compile/internal/*` (`internal/bitvec`, `internal/ssa/{ssa,dom,check,loop,live}.go`, `internal/goir/{op,type,value,block,func,pkg,summary,check,print}.go`, `internal/ipa/{ipa,plan}.go`, `internal/opt/{compile.go,devirtualize,inline,escape,prove}`, `internal/lower/{reflectdata,staticdata,liveness,dwarfgen,cabi,target}`, `internal/lir/{type,op,func,cgu,check}.go`, `internal/dag/cache.go`, `internal/testrun`) so engineers familiar with Go's compiler navigate immediately.
     - **IR & Pass Idioms**: Cross-linked `Edge{Block, Index}` (`b.Succs[i] ↔ c.Preds[j]`), `BlockKind` (`BlockPlain`/`BlockIf`/`BlockSwitch`/`BlockRet`/`BlockExit`/`BlockUnreachable`) with `Controls`, `OpSelectN`, `IsMemory()`/`MemoryArg()`, `Type.Identical`, `checkFunc`/`memCheck`, canonical `String()`/`LongString()` SSA printing, `compile.go`-style pass table, `-d=checkir`, `-m` opt diagnostics, `LLGOSSAFUNC` phase dumps, and reusable per-worker `ssa.Cache` + `ssa.SparseSet` buffers.
     - **Coding Style**: Short idiomatic Go receivers (`f`, `b`, `v`, `t`, `p`, `e`), flat early returns, `fmt.Stringer` on core IR enums/handles, and direct behavioral cross-checks against stdlib `go/types`.
   - All public APIs and internal IR layers follow an **object-oriented, method-first design** backed by cache-friendly arenas: semantic properties belong directly on the owning entity (`typ.HasHostLayout()`, `typ.CallConv()`, `obj.LinkSpec()`, `fn.Verify()`, `fn.DomTree()`, `facts.Func(sym).MaySuspend()`, `cgu.Verify()`).
   - **Monotonically Shrinking Op Dialects**: Every frozen stage boundary executes a mandatory full verifier asserting that eliminated high-level operations no longer appear; across the shared Stage 4→5 mid-end handoff inside `internal/dag`, a lightweight Stage 4 op-dialect check runs immediately after `opt.RunOn(work)` (before `coro.LowerInto(work)` begins, with full `work.Verify()` when `-d=checkir` is enabled), followed by the mandatory full `work.Freeze()` verification at Stage 5 exit prior to Stage 6.
2. **Standard-Library Go Frontend**:
   - Built directly on standard-library `go/ast`, `go/parser`, and `go/types` (with `types.Config.GoVersion` honoring per-module `go 1.24+` directives). Automatically tracks the latest Go language specification and provides zero-conversion interoperability across `xgo`, `llcppg`, `gopls`/LSP, and Go linters, paired with L1 binary `ExportData` caching so unchanged upstream packages are never re-parsed or re-typechecked.
3. **Single Source of Truth in Pure Go**: All Go semantic lowering (RTTI, interfaces, containers, concurrency, C-ABI, defer/EH, C-boundary unwind fence, precise GC shadow stack, SIMD normalization) executes **100% in pure Go**. Backends never implement parallel GC or Go semantic passes.
4. **Full `#3337` & Ecosystem Interop Compatibility**: Standard Go tooling (`go build`, `go vet`, `go list`) accepts all valid LLGo NewGen sources without modification — covering `#cgo llgo` inside `import "C"`, `//llgo:cdecl`/`//llgo:stdcall` on named function types, `//llgo:link` with placeholder bodies, `#cgo noescape`/`nocallback`, `structs.HostLayout`, runtime/stdlib-only `//llgointernal:tls`/`//llgointernal:gls`/`//llgointernal:weak`, dynamic `llvm.*` intrinsics, and C/C++ bindings (including CPython C API via `C.*`).
5. **Go-First, Maximum-GOROOT-Reuse, Zero-Libc-Preferred Runtime**: Reuse unmodified Go 1.24+ GOROOT standard library and pure-Go `runtime` code wherever possible; only `runtime`, `plugin`, and minimal compile-stub `runtime/cgo` are overlaid onto unmodified Go 1.24+ GOROOT. Runtime logic lives in Go; OS calls use direct Linux syscalls, macOS `libSystem`, Windows `kernel32`/`ntdll`, or Wasm/bare-metal primitives.
6. **Pluggable Concurrency & Standalone GC**: Concurrency model (`stackless` | `stackful` | `pthread`) is selected statically at compile time with zero runtime vtable overhead; GC lives in an independent host-testable package (`internal/runtime/gc`) driven by `GCModeCaps`.
7. **Clean 7-Package Public API Surface (Pure Go, Zero LLVM/CGo Transitive Deps)**: External tools import clean, frozen, read-only public packages; all compiler IR, passes, lowering, DAG execution, and LLVM backends remain strictly `internal/`.

### 2.1 Stock-Go Alignment Principle

LLGo aligns runtime data structures, state machines, and OS/signal semantics closely with Stock Go 1.23+ (`src/runtime`), diverging **only** where required by LLGo's stackless C-ABI execution model or where LLGo achieves a provable hardware-ceiling performance advantage:

- **Stock-Go-Aligned Subsystems**:
  - Per-`P` 4-ary timer heaps (`pState.timers`) with Go 1.23+ `Stop()`/`Reset()` stale-fire synchronization (`#3506`, in-flight);
  - Lock-free per-FD `pollDesc` (`rg`/`wg` states, embedded read/write timers, wakeup coalescing) and unified `M0` scheduler loop (planned; see [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md));
  - `GOMEMLIMIT` soft memory-limit pacing with a leaky-bucket anti-thrashing GC CPU limiter (`#3510`, in-flight; see [04-precise-gc.md](./04-precise-gc.md));
  - Hosted Linux worker `M` creation via `pthread_create` (`#3512`, in-flight), Unix default `SIGPIPE` -> `EPIPE` handling preserving `execve` `SIG_DFL` (`#3513`, in-flight), and Windows native IOCP `netpoll` (`#3511`, in-flight; see [05-runtime-sys-eh-cfence.md](./05-runtime-sys-eh-cfence.md)).
- **Authorized Divergences (Stackless C-ABI & Hardware-Ceiling Advantages)**:
  - Stackless inline leaf waiters and lazy bottom-up coroutine frames (`#3503`, merged);
  - Lock-free `selectgo` Pass-1 readiness hints, 2-way fast path, and zero-alloc per-G cached 4-way state (`#3504`, merged);
  - 64-hop coroutine execution chaining (`rtRunCoroChain`, planned);
  - Idle-`P`-aware cooperative preemption exempting compute-heavy goroutines when idle `P`s exist and no work is starving (in-flight; see [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md)).

---

## 3. Master Pipeline Flowchart

```mermaid
flowchart TD
    CLI["cmd/llgo (CLI)"] --> PUB_BUILD["build (Public API + build.Driver)"]
    CLI -. "injects Driver" .-> DAG["internal/dag (Priority Action DAG + 4-Layer Cache + Memory Backpressure)"]
    EXT["External Consumers (xgo / llcppg / IDE / CI)"] --> PUB_BUILD
    EXT --> PUB_FRONT["packages / types / directive / target / toolchain / diag (Public Pure-Go)"]
    PUB_BUILD -. "dispatches via build.Driver (no Go import)" .-> DAG

    DAG --> LOAD_GRAPH["packages.LoadGraph (5-20ms Streaming Metadata & File Graph, Zero go Subprocess)"]

    subgraph S1["Stage 1: Front (Package-Parallel -> Frozen types.Package + L1 ExportData)"]
        PARSER["internal/parser (stdlib go/ast + go/parser + directive + #cgo llgo + embed + asm GLOBL)"]
        CGO["internal/cgo (Direct C-ABI Rewrite, Zero _cgo_frame, Closure Elision, cgo -binding)"]
        TYPES["types.Check (stdlib go/types -> Frozen Read-Only types.Package / Type / Object + L1 ExportData)"]
        PARSER --> CGO
        PARSER --> TYPES
    end

    LOAD_GRAPH --> EARLY["Stage 1.5: Entry-Only Lightweight Type Check (L1 Exports) + Specialize + Graph.Prune"]
    EARLY --> PARSER

    subgraph S2["Stage 2: Canonical GoIR (Package-Parallel -> Frozen Canonical goir + L2 RawSummary; Drops AST/types.Info)"]
        GOIR_BUILD["internal/goir (Go-Semantic SSA + Monomorph + Base Mem2Reg/DCE + Runtime Policy)"]
        RT_OV["internal/runtime/overlay + gc (Go-First, Zero-Libc)"]
        RT_OV --> GOIR_BUILD
    end

    TYPES --> GOIR_BUILD

    subgraph S3["Stage 3: Pure-Metadata IPA (Whole-Program Fixed-Point -> Frozen ProgramFacts)"]
        IPA["internal/ipa (Reachability + MaySuspend + MaySafepoint + RTA/Factory Types + Interproc Escape, Zero IR Mutation)"]
    end

    GOIR_BUILD -->|"L2 RawSummary (metadata only)"| IPA

    subgraph S4["Stage 4: Single-Pass Forward Opt (Package-Parallel, Strict One-Way Order)"]
        OPT_INL["4.1 devirtualize (RTA/Factory/WPD) + 4.2 inline (Intra & Cross-Pkg, -pgo) + Cleanup"]
        OPT_ESC["4.3 escape (64/128KiB Stack Cap / dstack / Stack Map / NoCapture)"]
        OPT_BCE["4.4 prove (BCE + NilElim) + Intrinsics + CombineBytes + ClosureOpt + CWrapCoalesce + StripMining + FMV"]
        OPT_INL --> OPT_ESC --> OPT_BCE
    end

    GOIR_BUILD -->|"Frozen Canonical goir.Package"| OPT_INL
    IPA -->|"Frozen ProgramFacts"| OPT_INL

    subgraph S5["Stage 5: Compile-Time Coro Strategy (Package-Parallel, Zero Backtrack)"]
        CORO["internal/coro (stackless: 2-Symbol Public F + Private F$resume / Per-Site Spill / cframe | stackful/pthread: GoSpawn only)"]
    end

    OPT_BCE --> CORO

    subgraph S6["Stage 6: Monotonic Lowering goir -> lir (Package-Parallel, Strictly Ordered)"]
        L1["6.1 RTTI / Specialized EqHash / VTable / Interface / SwissMap Fast-Paths / Slice / String / Closure"]
        L2["6.2 C-ABI (sret/byval) + Per-Site CFence Split (NoCFence Exclusion)"]
        L3["6.3 Open-Coded Defer + DWARF invoke/landingpad (or SJLJ/SEH)"]
        L4["6.4 GCModeCaps-Driven Write Barriers + Single GC Shadow Stack (Base-Dedup + Shrink-Wrap)"]
        L5["6.5 lower Cleanup Pairing + cgu.Verify() Structural Gate (0 Go Ops, Package lir.CGU + Slim FuncSpec)"]
        L1 --> L2 --> L3 --> L4 --> L5
    end

    CORO --> L1

    subgraph S7["Stage 7: Backend, Link & Pipelined Test (CGU-Parallel -> Link -> Test)"]
        SHARD["Deterministic lir.CGU Sharder (Large Package CGU -> K Verified Shards, L3 Cache)"]
        LLVM["internal/backend/llvm (Imports ONLY lir + target: Go Bindings | Thin C++ Shim + Guarded WPD + -llvmpgo)"]
        P9["internal/plan9asm (GOROOT Plan 9 asm -> lir/LLVM)"]
        LINK["internal/linker (ld64/lld/lld-link/wasm-ld + Static .a CFence + ThinLTO Cache + WasmPack + Firmware)"]
        OUT["Executable / Library / Wasm / MCU Firmware / Pipelined Test Runner"]
        SHARD --> LLVM --> LINK --> OUT
        P9 --> LLVM
    end

    L5 --> SHARD

    SSA["internal/ssa (Shared Read-Only Graph Lib: CFG / DomTree / LoopInfo / Liveness / Cloner)"]
    SSA -.-> GOIR_BUILD
    SSA -.-> OPT_INL
    SSA -.-> CORO
    SSA -.-> L4
```

*Arrow legend: solid arrows (`-->`) denote compile-time data/artifact handoff; dashed arrows (`-.->`) denote injected interface dispatch (`build.Driver`) or shared read-only graph library usage (`internal/ssa`).*

### 3.1 Stage Ownership & Verification Status Navigation

| Stage | Input → Output | Owner | Dependency Gate (`arch_test`) | Verified Behavior Today | Phase 0 Pending Gate |
|---|---|---|---|---|---|
| **1 & 1.5 Front / Entry Prune** | Sources / Overlays → `packages.Graph`, frozen `directive.FileDirectives`, `types.Package` | `packages`, `directive`, `types`, `internal/parser`, `internal/cgo`, `internal/specialize` | Enforced (0 LLVM / 0 CGo on public pkgs; `specialize` ⊥ `goir`) | `target` 213-board JSON/inheritance; `directive` & `types` frozen isolation; `packages.Graph.Prune`; `internal/specialize` (`fmt`/`encoding/binary`/`encoding/json` entry rewrite & `Graph.Prune` wiring) | `toolchain.ResolveGo`, `packages.LoadGraph`/`Load`, `types.Check`, DAG Stage 1.5 wiring |
| **2 Canonical GoIR** | `types.Package` → frozen `goir.Package` + `goir.RawSummary` | `internal/goir` | Enforced (`goir` → `directive`, `types`, `ssa`) | `Derive`/`Freeze`, `Edge`, `KeepSucc`, `checkFunc`/`memCheck`, `HostLayout` ABI, `RawSummary.Digest`, semantic `FuncBodyHash` | Frontend AST/`go/types` → GoIR lowering |
| **3 Pure-Metadata IPA** | `[]*goir.RawSummary` → frozen `ipa.ProgramFacts` | `internal/ipa` | Enforced (`ipa` → `goir` only) | Fixed-point `ipa.Analyze` (reachability, RTA, factory devirt, $O(V+E)$ call propagation, interface-slot escape meet, init pruning), `PlanCache`/`PlanKey`, `ComputeSliceHash` (transitive inline/factory/devirt + `NeedsAllMethodTables`), `StartupConfig` separation | `internal/dag` end-to-end session plan-cache wiring |
| **4 Single-Pass Opt** | Frozen `goir.Package` + `ProgramFacts` → frozen `goir.Package` | `internal/opt` (`devirtualize`, `inline`, `escape`, `prove`) | Enforced (`opt` ⊥ `coro`/`lower`/`lir`) | Single-`Derive`/single-`Freeze` `opt.Run`, `-d=checkir`, `BodyReader` + `InlineCandidate`/`FuncBodyHash` cross-pkg expansion | `devirtualize`, `escape`, `prove`, full multi-block `inline` (`-pgo`), strip-mining |
| **5 Concurrency** | Frozen `goir.Package` + `ProgramFacts` → frozen `goir.Package` | `internal/coro` | Enforced (`coro` → `bitvec`, `ssa`, `goir`, `ipa`, `runtime/gc`) | Cross-target `CoroFrameABI` (`ILP32`, `W32/J32`, `LP64/J64`) cross-tested vs `internal/runtime/gc` | `coro.Lower` splitting + `ssa.BuildLiveness`/`Interference` |
| **6 Monotonic Lowering** | Frozen `goir.Package` + `ProgramFacts` → verified package `*lir.CGU` | `internal/lower` (`reflectdata`, `staticdata`, `liveness`, `dwarfgen`) → `internal/lir` | Enforced (`lower` ⊥ `opt`/`coro`; `liveness` ⊥ `goir`; `lir` → `ssa` only) | `liveness.Analyze` (`RootInput`→`Plan`, 4,096 linear fallback); `lir.CGU.Verify()` (type/reloc/`BlockInvoke`/landingpad/`ssa.VerifySSA`) | `lower.Run` end-to-end emission + positive/negative `gcPush`/`gcPop` & unwind `in_c_since` tests |
| **7 Backend, Shard & Link** | Verified `*lir.CGU` → sharded verified `*lir.CGU`s → `.o`/`.bc` → binary | `internal/dag`, `internal/backend`, `internal/backend/llvm`, `internal/linker` | Enforced (`backend` → `lir`, `target` only; `build` ⊥ LLVM/CGo) | `build.Driver`/`ErrNoDriver`; `dag.ObjectKey`/`StartupConfig`/`LinkKey`/`MemoryBudget` | `build.ExecDriver`, CGU sharder, LLVM emitter, linker & 3-way `benchcmp` (`fmt-literal`, `http-json`, `http-json-check`, `prod-async-svc-32w`, `gc-live-500k`) |

---

## 4. Public API vs. `internal/` Package Layout

### 4.1 Seven Exported Public Packages (Pure Go, Zero LLVM/CGo Transitive Deps)

> **API Stability Commitment**: All seven public packages remain **Provisional (`v0`)** during Phase 0 so interfaces can be refined against real vertical-slice feedback before freezing stability commitments in Phase 1+. Every public package has an explicit, independently verified consumer contract:
> - **Zero-LLVM Frontend Acceptance Criterion**: On a machine with **no LLVM or C toolchain installed**, an IDE or external tool importing `packages`, `types`, `directive`, `target`, `diag`, and `toolchain.ResolveGo` can load, parse, and type-check pure Go packages without triggering LLVM probing or downloads.
> - **Zero-LLVM `build` Decoupling**: `build` injects execution via `build.Driver` (explicit in-process LLVM driver wired by `cmd/llgo`, or pure-Go out-of-process `build.ExecDriver(llgoBin)`), keeping `build` free of LLVM/CGo transitive dependencies.

Layered strictly by dependency level (mechanically enforced by [internal/arch_test.go](../../internal/arch_test.go)):

| Level | Public Package | Source Definition | Purpose & Immutability Contract | Primary External Callers |
|---|---|---|---|---|
| **L0** | `github.com/xgo-dev/llgo/diag` | [diag/diag.go](../../diag/diag.go) | Structured diagnostics (`Span`, stable error `Code`, `Severity`, `FixHint`, `Bag`) | CLI, IDEs/LSPs, `xgo`, tests |
| **L0** | `github.com/xgo-dev/llgo/target` | [target/target.go](../../target/target.go) | Target `Spec`, canonical `Info`/`Caps`, ABI/data model descriptors, multi-inheritance JSON board schema (`FlexBool`, independent `WasmProfile`/`WasmProvider`) | `llcppg`, board/SDK authors, build tools |
| **L0** | `github.com/xgo-dev/llgo/directive` | [directive/directive.go](../../directive/directive.go) | Authoritative `#3337` (`//llgo:*` & `//llgointernal:*`), `#cgo llgo`, `#cgo noescape`/`nocallback`, `llgo.*`/`llgointernal.*`/`llvm.*`, and C-call safety catalog | `llcppg`, IDE/LSP servers, linters, `xgo` |
| **L1** | `github.com/xgo-dev/llgo/toolchain` | [toolchain/toolchain.go](../../toolchain/toolchain.go) | Split lazy discovery: `ResolveGo` (pure Go `GOROOT`/`GOTOOLCHAIN`, zero LLVM probing) and `ResolveNative` (LLVM/Clang/LLD/SDK/Wasm/Embedded), locked fetch, and fingerprinting | `xgo`, `llcppg`, IDEs, CI |
| **L1** | `github.com/xgo-dev/llgo/types` | [types/types.go](../../types/types.go) | Stdlib `go/types` wrapper preserving standard `go/types.Type`/`go/types.Object` as the inter-tool exchange currency while exposing nil-safe, frozen OO query handles (`pkg.Type(gt).HasHostLayout()`, `pkg.Object(o).LinkSpec()`), plus L1 `ExportData` codec | `xgo`, `llcppg`, IDE/LSP, linters, Stage 2 `goir` |
| **L2** | `github.com/xgo-dev/llgo/packages` | [packages/packages.go](../../packages/packages.go) | Zero-`go`-subprocess pure-Go loader depending ONLY on `*toolchain.GoToolchain` (zero LLVM): `Config.LoadGraph` (5–20 ms streaming metadata/file DAG for `internal/dag`) and `Config.Load` (`LoadMode` for external tools) | `xgo`, `llcppg`, IDE/LSP, linters, `internal/dag` |
| **L3** | `github.com/xgo-dev/llgo/build` | [build/build.go](../../build/build.go) | Programmatic build & test driver (`Session.Build`, `Session.Test`) decoupled via `build.Driver` (explicit in-process backend or `ExecDriver`), `SizeReport`, structured diagnostics (zero LLVM/CGo transitive deps) | `xgo`, CI systems, playgrounds, custom drivers |

### 4.2 Repository Directory Blueprint

```text
xgo-dev/llgo (dev)
├── cmd/
│   ├── llgo/                     # Retained full-parity CLI (build/run/test/cmptest/size/flash/monitor/debug/gdb/lldb/tool/...)
│   └── chore/                    # Maintenance & CI verification tools (check_std_symbols, linkname_audit)
├── diag/                         # [Public L0] Structured diagnostics
├── target/                       # [Public L0] Target Spec, Caps & JSON board definitions
├── directive/                    # [Public L0] Authoritative #3337 & #cgo llgo parser
├── toolchain/                    # [Public L1] Go & Native/Cross toolchain discovery & fingerprinting
├── types/                        # [Public L1] go/types wrapper -> frozen OO Package/Type/Object + HostLayout + L1 ExportData
├── packages/                     # [Public L2] Zero-go loader (LoadGraph streaming DAG + LoadMode API)
├── build/                        # [Public L3] Programmatic build/test API (zero LLVM transitive dep)
├── targets/                      # Built-in native, Wasm, and MCU target JSON / linker-script / boot files
├── verify/
│   └── lean/                     # Pinned Lean 4 core-lib proofs (zero Mathlib, axiom-audited in CI; non-Go dir)
└── internal/
    ├── bitvec/                   # Shared compact bitvectors (mirroring cmd/compile/internal/bitvec)
    ├── rtcontract/               # Shared compiler/runtime symbol & target-aware hardware intrinsic contracts
    ├── specialize/               # Stage 1.5 entry specialization (fmt, encoding/binary, encoding/json) and graph pruning
    ├── parser/                   # Stage 1: stdlib go/parser + directive + #cgo llgo + //go:embed + asm GLOBL
    ├── cgo/                      # Stage 1: Direct C-ABI rewrite + closure elision + Go 1.28 cgo -binding
    ├── ssa/                      # Shared read-only CFG/DomTree/Loop/Liveness/Coloring/SparseSet/Cache library (ssa, dom, check, loop, live, coloring)
    ├── goir/                     # Stage 2: Layer 1 Go-semantic SSA (op, type, value, block, func, pkg, check, print) + L2 RawSummary
    ├── ipa/                      # Stage 3: Pure-metadata whole-program fixed-point -> Frozen ProgramFacts
    ├── opt/                      # Stage 4: Pass driver (compile.go pass table, -d=checkir, LLGOSSAFUNC, FMV, strip-mining)
    │   ├── devirtualize/         # Stage 4.1: RTA, factory-return & guarded WPD devirtualization
    │   ├── inline/               # Stage 4.2: Unified intra- & cross-package cost-model inliner
    │   ├── escape/               # Stage 4.3: Single-pass post-inline escape analysis
    │   └── prove/                # Stage 4.4: Poset-based BCE & nilcheck elimination
    ├── coro/                     # Stage 5: Pluggable concurrency lowering (stackless/stackful/pthread)
    ├── lower/                    # Stage 6: Monotonic goir -> lir lowering driver
    │   ├── typelayout/           # Stage 6: Shared GoIR->LIR type mapper & SRet/ByVal call-signature ABI layout
    │   ├── reflectdata/          # Stage 6.1: RTTI descriptors, synthesized Eq/Hash, interface vtables
    │   ├── staticdata/           # Stage 6.1: Globals, //go:embed blobs, pkginit tables
    │   ├── liveness/             # Stage 6.4: Layer-2 LIR safepoint pointer liveness & GC stack maps
    │   ├── dwarfgen/             # Stage 6: DWARF variable, coroutine frame & inlined-call info
    │   ├── cabi/                 # Stage 6.2: C-call safety policies & per-site CFence wrapper emission
    │   └── target/               # Stage 6: Target-specific hardware intrinsics & direct syscall lowering
    ├── lir/                      # Stage 6: Layer 2 backend-agnostic SSA (type, op, func, cgu) + slim FuncSpec + Verify
    ├── backend/llvm/             # Stage 7: Dual LLVM adapters (Go bindings vs. ~3k LOC C++ shim + WPD)
    ├── plan9asm/                 # Stage 7: GOROOT Plan 9 assembly, go_asm.h generation & ABI signature extraction
    ├── dag/                      # Unified priority Action DAG + 4-layer cache + CGU sharding + backpressure
    ├── testrun/                  # Package test discovery, _testmain.go synthesis & test binary runner
    ├── linker/                   # Stage 7: Direct platform linkers + static .a cfence + wasmpack + firmware/flash
    └── runtime/
        ├── gc/                   # Shared GC/TLS/Coro ABI contracts & formal BFS models
        └── overlay/              # Minimal 3-package Go overlay (_files/{runtime,plugin,runtime_cgo})
```

---

## 5. Explicitly Retired Legacy Items

To keep the codebase lean and strictly aligned with [xgo-dev/llgo#3337](https://github.com/xgo-dev/llgo/issues/3337), the following legacy items are **explicitly retired** (emitting clear migration diagnostics pointing to their `#3337` replacements):
- **Deprecated legacy directives**: `//llgo:export` (use `//export` / `//go:wasmexport`), `//llgo:skip`, `//llgo:skipall`, `//llgo:env`, `//llgo:type C` / `stdcall` (use `//llgo:cdecl` / `//llgo:stdcall` on named function types), `LLGoFiles` (use standard sibling native files), and `LLGoPackage` (use `#cgo` / `#cgo llgo` inside `import "C"`).
- **Pre-Go-1.24 compatibility layers**: NewGen starts at Go 1.24. LLGo2 also supported Go 1.22 and 1.23. Retiring those target GOROOTs removes legacy pre-SwissMap `hmap`/`bmap` and pre-1.23 `abi`/timer shims.
- **Per-platform duplicate C runtimes**: All targets (Native, Wasm, Embedded) share one unified Go-first `internal/runtime/overlay` + swappable `internal/runtime/gc`.

---

## 6. Phased Delivery Milestones

| Phase | Deliverables & Exit Criteria |
|---|---|
| **Phase 0: Minimal Vertical Slice *(Mandatory Gate Before Public API Freeze)*** | Implement placeholder stubs (`toolchain.ResolveGo`, `packages.Config.Load`, `build.ExecDriver`, and Stage 1–7 core path) and prove the end-to-end 7-stage pipeline on a **single native target** (`darwin/arm64` or `linux/amd64`) with a real cross-package workload: package `p` (containing an interface call, `defer`/`recover`, and a C call) shared by two test binaries (`a.test` with implementation `A` only; `b.test` with `A` + `B`). Acceptance deliverables: (1) frontend/IDE `packages.Config.Load` executes on an LLVM-free host; (2) unwind path preserves `gcPop` and exits `in_c_since`; (3) `a.test` and `b.test` share `p`'s L1/L2 outputs while `ProgramFacts.SliceHash("p")` proves both safe L3 `.o` reuse (same assumptions) and automatic L3 `.o` invalidation (devirt target or behavior changed); (4) `internal/arch_test.go` (including transitive checks) and 32/64-bit `coro`/`gc` ABI tests pass; (5) Pass the native LLGo2 migration comparison below. **Only after Phase 0 passes are the 7 public APIs frozen and the platform matrix expanded.** |
| **Phase 1: Core Pipeline & Native Parity (P0)** | Proposals `01`–`07` core implementation: freeze 7 public packages + full-parity `cmd/llgo`, strict 7-stage forward pipeline (`goir` → `lir`), LLVM backend (including dynamic `llvm.*` intrinsics), `plan9asm`, Go-first zero-libc `runtime` (`//llgointernal:tls`/`gls`) + standalone `precise` GC (`weak`/`unique`/`mprof`), `stackless` M:N work-stealing `G/M/P` (`iter.Pull`, `cframe`, preemption, anti-blocking, thread-pool caps, `0 Hz` `os/signal`, `BeforeFork`), zero-`libffi` `reflect.Call`/`MakeFunc`, DWARF EH + per-site `CFence` + direct CGo, `GODEBUG`/`fips140`/`Stack(all=true)`, 4-layer Early-Cutoff cache + CGU sharding + streaming `packages.LoadGraph` priority DAG + `llgo tool compile`. Full pass on `darwin/arm64`, `linux/{amd64,arm64}` (glibc + musl), and GOROOT 1.24–1.27 stdlib suites. |
| **Phase 2: Peak Performance, C++/Python Interop, Debugging & Windows** | Dual LLVM adapter benchmark & default selection; C/C++/Go joint ThinLTO (`-lto=thin\|full` + disk cache) & Guarded WPD; C++ bindings (sibling `.cc`/`.cpp`/`.mm`, `#cgo CXXFLAGS`, Itanium EH/`noexcept` interop) & CPython C-API bindings via `C.*`; Darwin zero-`dyld` `__unwind_info` fast unwinder; Per-G `dstack` + stack small-SwissMap; `simd/archsimd` + FMV; full `windows/{amd64,arm64,386}` (`stdcall` 386, IOCP, SJLJ/SEH, `@rsp` response files); `-race`, `-asan`, `-buildmode=c-archive\|c-shared`, `plugin`, `-cover`, `-fuzz`, PGO, `testing/synctest`, `pprof`, `metrics`, `runtime/trace`; coroutine DWARF `DW_OP_plus_uconst`, external `.pcln`, unified `llgo debug` + GDB/LLDB plugins. |
| **Phase 3: Unified Wasm, Embedded & Optional Concurrency/GC Modes** | Same Go-first runtime + `linear`/`tiny`/`nogc` (plus optional `bdwgc` and `arena`) across Wasm 4 zero-Asyncify profiles (`wasi`, zero-`emcc` `gojs`, `emscripten` J32/J64 + `wasmpack` external DWARF/SourceMap v3/strip) and Embedded MCUs (`Cortex-M`, `RISC-V`, Xtensa Layer-2 IR, `targets/*.json`, pure-Go `.bin`/`.hex`/`.uf2`/ESP `.img`/DFU `.zip` packaging, `flash` 1200-bps/MSD/OpenOCD/BMP, `monitor` live symbolization, `-emulator`); full qualification of `stackful` and `pthread` concurrency modes; self-contained multi-platform release bundles. |

### Migration acceptance against LLGo2

Use [LLGo2 at 13f4a17](https://github.com/cpunion/llgo2/tree/13f4a17dc2184058e6d9e47046330eec795edc4f) as the implementation baseline. Phase 0 requires three columns on the same native machine: official Go, pinned LLGo2, and NewGen. Compare equivalent release and debug settings, verify program output, and carry each workload's individual result forward. Run time, build time, resident memory, and stripped bytes have separate acceptance results. The Phase 0 workloads and cache states are specified in [the build proposal](07-build-dag-cache-toolchain.md#7-llgo2-migration-measurements). The end-to-end measurements are pending.

Phases 1–3 deliver the two LLVM adapters. Non-LLVM backends and mixed-backend linking are deferred. The verified LIR boundary supports additional emitters, and `Backend.ID()` and `Backend.Fingerprint()` identify the emitter in the object cache. Future mixed-backend links must validate target and ABI compatibility.

---

## 7. Pre-Implementation Formal Verification Gate

Architecture & key-algorithm formal verification is a **mandatory merge gate** (preserving the one-way layered Go package DAG enforced by `internal/arch_test.go`; Lean 4 proofs live in non-Go `verify/lean/` and Go checkers/models live in existing packages' `*_test.go` files).

### 7.1 Verification Scope, Evidence Tiers & Phase 0 Handoff

The 8-group verification suite answers three concrete compiler-correctness questions before full implementation begins:
1. **Semantic preservation across IR rewrites & lowering**: Do CFG/Phi folds (`KeepSucc`), memory-token chains, `BlockInvoke` unwind dominance, `Defer` ordering, large-aggregate lowering (`VerifyAggregateLimit`), and Go ABI layouts (`*funcval`, `sync/atomic.align64`, `CoroFrameABI`) preserve Go semantics?
2. **Incremental cache soundness**: Across multi-entry and multi-application builds (`a.test` vs. `b.test`, `-ldflags -X`, shared stdlib `KeepAllSafeStd`, external `.a`, and open-world plugins), do production cache keys reuse artifacts whenever safe and invalidate whenever any consumed fact changes?
3. **GC, coroutine, and C-interop safety**: Under concurrent interleavings of STW, C calls, C→Go callbacks, exception unwinding, `sysmon` retake, hybrid write barriers, scheduler parking/waking, and SwissMap iteration, can a live Go heap root be missed by the scanner or a wakeup be lost?

Different verification methods establish **different strengths of evidence** — each tier states explicitly what it proves and what remains outside its scope:

| Evidence Tier | What It Proves | What It Does **Not** Prove |
|---|---|---|
| **1. Lean 4 Core-Lib Proofs** (`9` files, `56` theorems, zero Mathlib) | Machine-checked mathematical soundness of abstract rules under explicit hypotheses (e.g. valid & compatible-class coloring ⇒ valid slot plan; cross-suspend native-stack escape soundness; deterministic hybrid CGU sharding partition, cross-shard visibility promotion, coroutine pair co-location & single-edit isolation; `matchH2_64` zero false negatives; `CFence` epoch saturation; post-rounding `SliceGrow` overflow checks; cache projection soundness). | Does not prove that Go source code refines the abstract Lean model without encoding drift. |
| **2. Bounded Go BFS State Models** (`internal/runtime/gc`, `internal/coro`, `internal/lower`) | Exhaustive safety invariants and reverse-BFS terminal-state reachability across **every** interleaving within declared bounds (e.g. 2M/1P/1 STW, SC memory ordering, no injected kernel spurious wakeups, `tokens <= waiters`, adversarial 3-step GC scanning). | Does not prove fairness-dependent liveness under arbitrary OS schedulers or weak-memory hardware fencing beyond SC. |
| **3. Independent Production-API Checkers + Negative Mutants** (`internal/{goir,lir,liveness,ipa,dag,lower,coro}`) | Direct behavioral verification of implemented production APIs (`goir`, `lir`, `liveness.Analyze` at `4096`/`4097` roots, `ipa.PlanKey`/`ComputeSliceHash`/`NewFactsFromSummariesWithOptions`, `dag.ObjectKey`/`LinkKey`/`ObjectFlight`, `CGU.VerifyAggregateLimit`, `coro.FrameLayout.PtrBitmap`), proven sensitive via injected mutants that fail cleanly. | For unimplemented stages, checkers currently run against hand-built artifacts or reference models rather than compiler-generated IR. |
| **4. Stock-Go External Ground Truth** (`go/types.SizesFor`, live `unsafe`/`sync/atomic`/`reflect`, `go build` fixtures) | Anchors Go-observable layout, reflection, `-ldflags -X`, and HTTP/recover behavior directly to stock Go so implementation and formal models cannot drift together from Go semantics. | Covers only the concrete types, target architectures, and behavioral fixtures explicitly included in the cross-checks. |

**Verified Today vs. Phase 0 End-to-End Handoff**: Production API contracts (`goir`, `lir`, `liveness.Analyze`, `coro.FrameLayout`, `ipa.Analyze`/`PlanCache`/keys/propagation/escape summaries, `dag` cache keys/`ObjectFlight`, `packages.Graph.Prune`, and stock-Go ABI/fixture baselines) are verified live in CI today. Unimplemented stages — specifically `coro.Lower`, `lower.Run`, and native NewGen compilation of `http-json-check` and the LLGo2 benchmark suite — remain Phase 0 deliverables; their first real compiler outputs plug directly into the existing checkers (such as `verifyLIRShadowFrameBalance` and `CGU.VerifyAggregateLimit`) as executable acceptance gates.

### 7.2 Completion Criteria
1. **Explicit scope & assumptions**: Every Lean 4 theorem states its input hypotheses, compiles under `-DwarningAsError=true`, and appears in the explicit required-file and required-theorem manifests of `verify/lean/check.sh` (all 9 required `.lean` files verified present on full runs; 56 audited theorems restricted strictly to `{propext, Classical.choice, Quot.sound}` — zero `sorry`, zero `Lean.ofReduceBool`/`Lean.trustCompiler`, zero Mathlib). Every bounded explicit-state model states participant bounds, state bounds, memory ordering, and distinguishes "terminal state remains reachable from every reachable state" from fairness-dependent termination.
2. **Mutant rejection**: Every checker, theorem suite, and protocol model includes negative mutants that violate each guarded property and fail with a readable input or minimal counterexample trace.
3. **Real-API binding**: Implemented compiler contracts (`goir`, `lir`, `liveness`, `coro.FrameLayout.PtrBitmap`, `ipa.PlanKey`/`ComputeSliceHash`, `dag.ObjectKey`/`StartupConfig`/`LinkKey`, `packages.Graph.Prune`) are verified directly against their real Go APIs and real artifacts by independent checkers sharing zero algorithm code.
4. **Provisional-stage executable contracts**: Unimplemented stages (`coro.Lower`, `lower.Run`) ship proven specifications, executable reference models, positive/negative vectors, and artifact-consuming checkers (`coro.FrameLayout.PtrBitmap` scanner & `*lir.CGU` CFG shadow-stack balance verifier) so the first Phase 0 outputs plug directly into the same checkers.
5. **Mandatory CI execution**: `.github/workflows/newgen.yml` runs three separate jobs (`newgen`, `formal-models`, and `lean4-proofs` pinned to `leanprover/lean4:v4.37.1`), treating any missing tool, warning, skipped check, missing manifest theorem, or disallowed axiom as a hard failure.
6. **Stock-Go Observable-Equivalence Ground Truth**: Formal proofs and checkers prove internal consistency against a stated specification — they cannot by themselves catch a specification that diverges from Go. Every Go-observable ABI, layout, reflection, `-ldflags -X`, and runtime contract MUST therefore also be anchored directly to stock Go (`unsafe.Sizeof`/`Alignof`/`Offsetof` on live host Go, `go/types.SizesFor("gc", arch)`, and executable stock-Go reference fixtures such as `TestHTTPJSONCheckFixture` and `TestLDFlagsXStockGoBaseline`) so implementation and formal checks never drift together from Go semantics.

### 7.3 Eight-Group Verification Acceptance Table

| Group & Spec | Model Bounds & Assumptions | Verification Method | Bound Artifact / Code | CI Entrypoint |
|---|---|---|---|---|
| **1. Stage boundaries, IR ownership, CFG/`KeepSucc`, call memory chain, `CGU.AddrSize` relocs, unreachable-block operands, `invoke` edge-removal dominance & Escape provenance (incl. cross-suspend native-stack safety)** | Strictly one-way layered package DAG; synchronized `preds`/`phiArgs`; linear `TypeMem` token; lock-free lazy `goir.Func` `DomTree`/`Loops` caching strictly on committed immutable functions; explicit `CGU.AddrSize` (4/8) for pure-data relocations & `PhysPtr` checks; valid non-void `TypeID(0)` globals; all-block (reachable + unreachable) operand `ValueID` checks; `BlockInvoke` normal-edge dominance (incl. merge blocks & Phi incoming edges); provenance semantics with `callNoEscape` contract, SSA loop-header dominance, and cross-suspend native-stack promotion (`internal/escape/suspend.go` & `internal/coro/promote.go`) | Lean 4 theorems (`KeepSucc.lean`, `Escape.lean` incl. `cross_suspend_stack_sound` & `cross_suspend_dangling_counterexample`) + independent Go checkers (edge-removal reachability, `AddrSize` pure-data reloc bounds, unreachable-block operand checks, zero shared `DomTree`, 16-goroutine `-race` cache/frontier tests) & import guardrail (mutants: wrong `KeepSucc` edge, stale `TypeMem`, builder-alias write, LP64 pure-data `[4..12)` reloc, unreachable invalid `ValueID(99)`, invoke use in unwind & merge blocks, plain jump to landingpad, stale loop slot read, dangling cross-suspend native stack pointer) | [verify/lean/KeepSucc.lean](../../verify/lean/KeepSucc.lean), [verify/lean/Escape.lean](../../verify/lean/Escape.lean), [internal/arch_test.go](../../internal/arch_test.go), [internal/goir/verify_formal_test.go](../../internal/goir/verify_formal_test.go), [internal/goir/domcache_test.go](../../internal/goir/domcache_test.go), [internal/lir/verify_formal_test.go](../../internal/lir/verify_formal_test.go) | `lean4-proofs` (`check.sh`), `formal-models` (`go test -race ./internal/goir ./internal/lir`), `newgen` (`./internal`) |
| **2. IPA propagation, shared-stdlib de-specialization, cross-pkg escape precision, `-ldflags -X` A→B→A L2-share/L3-isolate, concurrent `ObjectFlight`, unmodified production cache keys & deterministic hybrid CGU sharding** | Trusted collision-free SHA-256 digest boundary; UNMODIFIED production `PlanKey`, `NewFactsFromSummariesWithOptions` ($O(V+E)$ reverse-edge worklist transitive `DirectCalls` propagation with conservative seeding for missing direct callees and unresolved interface calls), `ComputeSliceHash` (incl. `ReadOnlyParamMask`, `RetSlotParamMasks` with conservative `HasExactReturnSlots` coarse-summary fallback, `InlineCandidate` slice isolation, and unified `IsSharedStdPkg` / `IfaceSlotForPkg` / `FactoryMethodForPkg` / `NeedsAllMethodTablesForPkg` de-specialization across full shared closures vs. partial-shared & `HasCCallback` invalidation), `ObjectKey`, `StringOverridesConfig` (`-ldflags -X` in Stage 6.1, never Stage 2), `StartupConfig`, `LinkKey` (real object & external `.a` content digests in linker order), `ObjectFlight` in-flight singleflight (incl. leader `panic` / `GODEBUG=panicnil=1` `panic(nil)` / `Goexit` error propagation & retry), and Stage 7 `lir.ShardCGU` hybrid sharding (exact disjoint partition, `#solo.<baseSym>` huge-function isolation, atomic `F`/`F$resume` co-location preserving `LinkInternal`, cross-shard `LinkExternal + VisHidden` promotion, single-owner private/TLS global co-location, and single-function edit isolation); closed-world monomorphic binding (`I.M → impl.A.M`) vs transitive open-world `PluginHostOpenWorld=true` (`app.F → dep.G → I.M`, forbidding unconditional `MonomorphicTarget()`) | Lean 4 theorems (`CacheSoundness.lean`, `CGUSharding.lean`) + direct production `NewFactsFromSummariesWithOptions` transitive/unknown-callee/unresolved-iface/4096-chain-order tests, white-box `ProgramFacts.ComputeSliceHash`, open-world propagation/devirt, `ReadOnly`/`RetSlot`/coarse fallback & `InlineCandidate` isolation, and full-closure vs. partial-shared & `HasCCallback` `KeepAllSafeStd` contrast spec (`internal/ipa/formal_cache_test.go`) + unmodified production-key clean-vs-cached build suite incl. `A→B→A` `-ldflags -X`, double-entry shared-stdlib reuse, backend switch & `-race` concurrent `ObjectFlight` + panic/`panicnil=1`/retry (`internal/dag/formal_model_test.go`) + independent `lir.ShardCGU` partition/visibility/co-location/edit-isolation checker (`internal/lir/shard_formal_test.go`) + `packages.Graph.Prune` (mutants: non-transitive open-world IPA, open-world unconditional `MonomorphicTarget()`, leak entry devirt into shared stdlib, drop `StartupConfig`, drop local CGU digest on `PlanKey` hit, drop external `.a` digest from `LinkKey`, drop `-X` `StringOverridesConfig`, dropped/duplicated shard func, unpromoted `LinkInternal` cross-shard ref, split `(F, F$resume)` pair) | [verify/lean/CacheSoundness.lean](../../verify/lean/CacheSoundness.lean), [verify/lean/CGUSharding.lean](../../verify/lean/CGUSharding.lean), [internal/ipa/ipa.go](../../internal/ipa/ipa.go), [internal/ipa/plan.go](../../internal/ipa/plan.go), [internal/ipa/formal_cache_test.go](../../internal/ipa/formal_cache_test.go), [internal/dag/cache.go](../../internal/dag/cache.go), [internal/dag/formal_model_test.go](../../internal/dag/formal_model_test.go), [internal/lir/shard.go](../../internal/lir/shard.go), [internal/lir/shard_formal_test.go](../../internal/lir/shard_formal_test.go) | `lean4-proofs`, `formal-models` (`go test -race ./internal/ipa ./internal/dag ./internal/lir`) |
| **3. Safepoint root liveness, shared slot coloring (`ColorCoLive` / `ColorCompatible`) & `4096`/`4097` fallback, call-boundary root handoff, `CoroFrameABI`, `go/types.SizesFor` `TypeLayout`/`*funcval`/`align64`/`AllocNoScan`** | NewGen Call-Boundary Root-Handoff ABI (Go→Go callee roots live pointer params before first safepoint including thunks/wrappers; external/C/`uintptrescapes` calls pass base roots via `KeepAlives`); shared `internal/ssa/coloring.go` (`DefaultMaxColorNodes = 4096`, `ColorCoLive`, `ColorCompatible`) & compact tracked-value `ssa.BuildLiveness`/`Interference`; 1-word `*funcval` Go function values (`struct { F func(); B byte }` & `[3]` arrays); `sync/atomic.align64` / `internal/runtime/atomic.align64` 8-byte alignment (`struct { B byte; A atomic.Int64 }` = 16 B, `A@8` on ILP32 `386`); ILP32 (`386`), Wasm32 (`W32`/`J32`), LP64 (`amd64`/`arm64`/`J64`) | Lean 4 theorem (`SlotAlloc.lean`, incl. `compatible_coloring_yields_valid_plan`) + independent backward dataflow oracle & `Plan` checker on full `liveness.Analyze` (`4096` & `4097` roots) + compact sparse `ssa` liveness/interference tests + stdlib `go/types.SizesFor("gc", arch)` & host `unsafe`/`sync/atomic` cross-checked `TypeLayout`/`*funcval`/`align64`/`AllocNoScan` oracle + `CoroFrameABI` host/cross-target tests (mutants: missing root, slot collision, bitmap mismatch, `AllocNoScan` on pointer struct / string / `*funcval`) | [verify/lean/SlotAlloc.lean](../../verify/lean/SlotAlloc.lean), [internal/ssa/coloring.go](../../internal/ssa/coloring.go), [internal/ssa/live.go](../../internal/ssa/live.go), [internal/lower/liveness/liveness.go](../../internal/lower/liveness/liveness.go), [internal/lower/liveness/verify_formal_test.go](../../internal/lower/liveness/verify_formal_test.go), [internal/goir/verify_formal_test.go](../../internal/goir/verify_formal_test.go), [internal/coro/abi_test.go](../../internal/coro/abi_test.go) | `lean4-proofs`, `formal-models` (`go test -race ./internal/ssa ./internal/lower/liveness ./internal/goir ./internal/coro`) |
| **4. Cooperative STW × C→Go callback × C-return (normal Go-ptr & unwind `ex.val.data`) × `sysmon` retake × 3-step scanner observation × `BeforeFork` × runtime mutex** | 2 Ms, 1 P, 1 STW cycle, 1 C call with explicit C→Go callback (exits `cInC`, allocates Go heap payload, registers `oldHolder` BEFORE re-entering `cInC`); runtime-owned `@runtime.ehPayloadData` extraction (never hardcoded byte offset); SC single-state-word atomic protocol; keeping `oldHolder` rooted until AFTER `CAS(cInC→cGo)`/`exitsyscall` & `installNewHolder` proves scanner completeness (publishing `%ex_root_slot` before `CAS` remains an ABI safeguard); adversarial 3-step scan (`new→temp→old`); separate `BeforeFork` × STW × `rtLock` model | Exhaustive pure-Go BFS explicit-state model + reverse-BFS terminal-reachability checking 3 safety invariants (Execution Authority, STW Consistency, Scanner Observation Completeness `payloadSeenByScanner`) (mutants: split `cur_p`/`detached`, ignore STW on unwind, early drop of last enumerable root before exit CAS, unfrozen mid-scan root handoff, callback omits `oldHolder` registration, AB-BA fork lock, wait STW holding `rtLock`) | [internal/runtime/gc/stw_model_test.go](../../internal/runtime/gc/stw_model_test.go), [internal/runtime/gc/gmp_handoff_model_test.go](../../internal/runtime/gc/gmp_handoff_model_test.go), [02-ir-ssa-opt-lowering.md](./02-ir-ssa-opt-lowering.md) (synced LIR example incl. `bb_exit_slow`), [04-precise-gc.md](./04-precise-gc.md) | `formal-models` (`go test -race -v -run '^TestFormal' ./internal/runtime/gc`) |
| **5. Per-site `CFence` 4-byte epoch saturation, 2-site isolation & concurrent `dlopen` / probe ordering** | `UNINIT=0`, odd active epochs `1..0xFFFF_FFFD`, fenced `tok+1 ∈ [2..0xFFFF_FFFE]` (never `0`), permanent `SATURATED=0xFFFF_FFFF` (forces fenced execution even for safe targets); in-flight calls bind target at C entry; SC loader (`publishUnsafeDSO` before `bumpEpoch`) & caller (`readEpoch` before `inspectDSO`); 2 callers + 1 loader + 2-site `(cacheHit, execMode)` isolation | Lean 4 theorem (`CFenceEpoch.lean`) + exhaustive pure-Go BFS model + 2-site `(cacheHit, execMode)` isolation/saturation test (mutants: read epoch after probe, bump epoch before DSO publish, naive 4-byte wraparound to `1`) | [verify/lean/CFenceEpoch.lean](../../verify/lean/CFenceEpoch.lean), [internal/lower/cfence_model_test.go](../../internal/lower/cfence_model_test.go), [05-runtime-sys-eh-cfence.md](./05-runtime-sys-eh-cfence.md) | `lean4-proofs`, `formal-models` (`go test -race -v -run '^TestFormal' ./internal/lower`) |
| **6. Hybrid write barrier (Yuasa + Dijkstra), atomic alloc & published Allocate-Black, parallel mark termination & post-rounding `SliceGrow`** | 3-object small heap, 1 mutator (`inAlloc` guard, mid-cycle alloc published into reachable graph via Allocate-Black, per-M buffered WB), 1 collector (STW1/ConcMark/STW2 flush), 1 parallel mark helper (`workerLocal`); 32 SIMD-aligned size classes (`8..4096 B`) & post-rounding `checkedAllocBytes` (`roundUpSize(count*elemSize) < limit`) | Lean 4 theorem (`SliceGrow.lean`, incl. `roundUpSize(2^32-1)=2^32` counterexample) + exhaustive pure-Go BFS small-heap model (mutants: no `inAlloc` guard, drop hybrid WB, skip STW2 WB flush, ignore helper local buffer, Allocate-White during ConcMark) | [verify/lean/SliceGrow.lean](../../verify/lean/SliceGrow.lean), [internal/runtime/gc/mark_wb_model_test.go](../../internal/runtime/gc/mark_wb_model_test.go) | `lean4-proofs`, `formal-models` (`go test -race -v -run '^TestFormal' ./internal/runtime/gc`) |
| **7. GMP per-P `runq` steal, `llgo2`-faithful packed `parkState` (`tokens <= waiters`), `GOMAXPROCS` P-retire, buffered channel ring/wait & timer generation + composed wake** | Composable bounded SC models (no injected kernel spurious wakeups): `runq` (ring 2, owner + thief, 3 enqueues), `GOMAXPROCS(2→1)` retire + Dekker sleep recheck, `llgo2`-faithful packed `parkState` (`(waiters<<32)\|tokens`, `m_park_enter` → recheck → `futex_wait`/`m_park_exit`, 3-step `wakep` token-CAS → `futexSeq++` → `futex_wake`, strict `tokens <= waiters` & zero lost-wakeup deadlocks within bounds), buffered chan (`cap=1`, 2 senders, 2 receivers, `PARKING→WAITING/WOKEN`), timer generation composed with `due→enqueue→wakep` | Exhaustive pure-Go BFS + reverse-BFS terminal-reachability models (mutants: skip thief head CAS, skip `runq` drain on P retire, skip Dekker sleep recheck, skip post-`m_park_enter` recheck, issue wake token when `waiters==0`, skip channel post-enqueue retry, split-lock timer reset) | [internal/coro/sched_model_test.go](../../internal/coro/sched_model_test.go), [internal/coro/sched_retire_model_test.go](../../internal/coro/sched_retire_model_test.go) | `formal-models` (`go test -race -v -run '^TestFormal' ./internal/coro`) |
| **8. Open-coded `Defer`, real `*lir.CGU` CFG LIFO `gcPop` & large-aggregate shape checkers, `CoroSplit` raw `words[0]`/`PtrData`/`PtrBitmap` scanner & Go 1.24+ SwissMap (`matchH2_64`/`Probe`/`MapIter`)** | Acyclic open-coded region (runtime panic/`Goexit` re-entry assumed); real `*lir.CGU` normal/unwind CFG LIFO frame-handle stack enforcing Proposal 02's 2-arg `(tls, frame)` ABI (`ArgID(1)` checked at every `gcPush`/`gcPop` & CFG merge); universal production `(*lir.CGU).VerifyAggregateLimit(lower.MaxScalarAggregateBytes)` enforcing by-address large-aggregate lowering (`> 64 B` via `OpMemmove`/`OpMemset`/`OpGEP`/`sret`/`byval`, zero oversized by-value SSA definitions/operands across ALL opcodes including `OpInlineAsm`, `OpCall`, `OpLoad`, and signatures); real `coro.FrameLayout` raw `words[0]` + `PtrData` + `PtrBitmap` scanner (nested parent+child suspend); full 64-bit `ctrl : UInt64` `laneMSB (matchH2 ctrl h2) j` + power-of-2 `2^k` triangular probing; SwissMap `MapIter` (`1,372` mutation scenarios) | Lean 4 theorems (`Defer.lean`, `SwissMap.lean` incl. 64-bit `matchH2_64_no_false_negatives` & `matchH2_64_never_empty_deleted`) + real `*lir.CGU` 2-arg `(tls, frame)` LIFO identity & universal production `CGU.VerifyAggregateLimit` checkers + real raw `words[0]`/`PtrBitmap` CoroSplit interpreter + exhaustive `MapIter` model (mutants: clear defer bit after call, premature/missing/unbalanced/swapped-LIFO-same-TLS/missing-TLS `gcPush`/`gcPop` in real LIR, 32 KiB by-value `OpLoad`/`OpCall` & 72 B `OpInlineAsm` struct result, drop spill bit in `PtrBitmap`, zero `words[0]` child link, zero `PtrData`, skip dead-slot zeroing, wrong resume state, eager fast-path alloc, pre-body iter advance) | [verify/lean/Defer.lean](../../verify/lean/Defer.lean), [verify/lean/SwissMap.lean](../../verify/lean/SwissMap.lean), [internal/lir/check.go](../../internal/lir/check.go), [internal/lower/defer_formal_test.go](../../internal/lower/defer_formal_test.go), [internal/lower/agg_shape_formal_test.go](../../internal/lower/agg_shape_formal_test.go), [internal/coro/corosplit_formal_test.go](../../internal/coro/corosplit_formal_test.go), [internal/runtime/gc/mapiter_model_test.go](../../internal/runtime/gc/mapiter_model_test.go) | `lean4-proofs`, `formal-models` (`go test -race -v -run '^TestFormal' ./internal/lower ./internal/coro ./internal/runtime/gc`) |

### 7.4 Zero-Brain-Split Formal & Efficiency Gate Strategy

To prevent specification drift between compiler tables, runtime sources, generated machine code, and performance budgets, LLGo enforces mechanical checks directly against production ASTs, IR, `-O2` disassembly, state-space models, and exact efficiency counters:

1. **Architecture & Import Layer Guardrails (Merged)**: [internal/arch_test.go](../../internal/arch_test.go) (`TestImportLayerBoundaries`, `TestArchGuardrailRejectsCounterexamples`, `TestRepoWindowsSafeFilenames`, executed via `go test ./internal` and `-run TestArch`) mechanically enforces the one-way package DAG and zero LLVM/CGo transitive imports in public packages.
2. **Production Go AST Audits**:
   - [TestFormalNoUnwindRuntimeAudit](../../internal/dag/nounwind_audit_test.go) parses the real Go AST of every resolved `NoUnwind` runtime/intrinsic symbol across target configurations to eliminate panicking calls and SwissMap safepoint omissions (`#3500`, merged);
   - [TestFormalRuntimeSharedFieldAtomicAudit](../../internal/runtime/overlay/runtime_atomic_ast_audit_test.go) audits real runtime Go ASTs for non-atomic shared-field accesses, paired with [TestRuntimeFiveColorEffectGate](../../internal/runtime/overlay/runtime_coloring_gate_test.go) for effect/lock-safety contracts (merged);
   - `TestHardwareIntrinsicParityWithRTContract` (`internal/lower/target/intrinsics_parity_test.go`, `#3505`, in-flight) verifies exact 1:1 AST parity between `internal/rtcontract` and [internal/lower/target/intrinsics.go](../../internal/lower/target/intrinsics.go).
3. **ARM64 / AMD64 `-O2` Instruction-Level Gates**: Real LLVM `-O2` assembly audits verify hot runtime paths ([sched_hotpath_inst_test.go](../../internal/runtime/overlay/sched_hotpath_inst_test.go), [procpin_inst_test.go](../../internal/runtime/overlay/procpin_inst_test.go), [select_fastpath_inst_test.go](../../internal/runtime/overlay/select_fastpath_inst_test.go), merged; per-`P` timer gates in `#3506` and cold-TLS/WB/chan gates in `#3508`, in-flight), catching instruction inflation, forbidden RMW atomics, TLS hoisting, or cold-call leakage onto fast paths.
4. **Exhaustive BFS State-Space Models**: Pure-Go bounded BFS models with negative mutants cover `LockOSThread` ([lockosthread_model_test.go](../../internal/runtime/gc/lockosthread_model_test.go), merged `#3503`), `select` fast paths ([select_fastpath_model_test.go](../../internal/coro/select_fastpath_model_test.go), merged `#3504`), per-`P` timers (`#3506`), `netpoll_owner` and `gomaxprocs_shrink` (`#3507`), Windows futex buckets (`#3511`), and idle-`P` preemption (`preempt_idle_core`, in-flight).
5. **Two-Layer Exact Efficiency Counting Gates (In-Flight)**:
   - **Layer 1 (Always-On)**: Exact budgets on heap `alloc`, `cframe` reuse, and compile-time `MaySuspend`, suspend-site, `$resume`, and `gcAllocObject` counts, guarded by non-vacuity self-tests;
   - **Layer 2 (`-tags=llgo_sched_stats`)**: Zero-cost build-tag-gated runtime scheduler counters (`forcedPreemptions`, `preemptSuspends`, `suspends`, `parks`, `futexWakes`, `netpollBreaks`, `watchdogWakes`, `extraMSpawns`) mechanically verified to emit `+0` instructions when the tag is off (see [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md)).

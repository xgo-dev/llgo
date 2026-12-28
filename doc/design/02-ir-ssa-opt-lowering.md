# Proposal 02: Two-Tier SSA IR (`goir` / `lir`), Shared `internal/ssa`, `ipa` & Zero-Backtracking Lowering

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [01-frontend-directives-cgo.md](./01-frontend-directives-cgo.md)  
> **Pipeline Layers**: GoIR (`goir`), IPA (`ipa`), Opt (`opt/{devirtualize,inline,prove,preempt,escape}`), Lower (`lower/{typelayout,reflectdata,staticdata,liveness,gcshadow,dwarfgen,target,simd}` → `lir`)  
> **Packages**: `internal/bitvec`, `internal/bincodec`, `internal/ssa`, `internal/goir`, `internal/goir/summary`, `internal/ipa`, `internal/opt` (`devirtualize`/`inline`/`prove`/`preempt`/`escape`), `internal/lower` (`typelayout`/`reflectdata`/`staticdata`/`liveness`/`gcshadow`/`dwarfgen`/`target`/`simd`), `internal/lir`, `internal/llvmfmv`

---

## 1. Core Architectural Principle: Zero-Backtracking Cross-Stage Pipeline & IR Ownership

LLGo NewGen prevents cross-stage pass oscillation and shared-IR aliasing bugs structurally through four hard rules:
1. **Two Physically Distinct IR Packages (`internal/goir` and `internal/lir`)**: Go's type system prevents backends from ever receiving an unlowered Go op.
2. **Mechanically Enforced One-Way `import` DAG** (verified by [internal/arch_test.go](../../internal/arch_test.go)):
   ```text
   types -> internal/goir -> internal/ipa -> internal/opt -> internal/coro -> internal/lower -> internal/lir -> internal/backend/llvm
   ```
   Because `go build` only rejects import *cycles* and does not prevent illegal acyclic layer skips, `internal/arch_test.go` enforces the exact allowed import matrix in `go test` (`internal/lower` cannot import `internal/opt` or `internal/coro`; `internal/lir` imports only `internal/ssa`; `internal/backend` imports only `internal/lir` + `target`).
3. **Explicit Snapshot Ownership, Shared Mid-End Working Package & Analysis Invalidation**:
   - **Frozen Snapshots**: Once Stage 2 emits a canonical `*goir.Package` (cached in L2 and shared concurrently across multiple targets such as `a.test` and `b.test`), it is strictly **read-only**. Raw mutable backing slices are never leaked (`Func.Blocks()` is omitted in favor of `NumBlocks()`/`Block(id)`; operands are read via `NumArgs()`/`ArgID(i)`/`Arg(i)`).
   - **Shared Mid-End Working Package (`internal/dag` Orchestrating `opt.RunOn` → `coro.LowerInto`)**: Per [internal/arch_test.go](../../internal/arch_test.go), `internal/dag` is the sole package importing both `internal/opt` and `internal/coro`. To eliminate a redundant whole-package `Derive()` copy and full-package verification between Stage 4 and Stage 5, `internal/dag` derives **one** mutable working package at Stage 4 entry via `work := canonical.Derive()` (automatically freezing `canonical`, retaining unmodified functions zero-clone, and isolating type/symbol/global/embed/summary tables), runs Stage 4 passes in-place via **`opt.RunOn(work, ...)`** (each pass cloning only modified functions into single-owner `*goir.FuncBuilder`s via `fn.CloneInto(work)` / `fn.CloneVariantInto` and committing via `work.ReplaceFunc(fb)` / `work.AddFunc(fb)`), executes the lightweight Stage 4 op-dialect check (or full `work.Verify()` between passes when `-d=checkir` is enabled), runs Stage 5 in-place via **`coro.LowerInto(work, ...)`**, and calls `work.Freeze()` **once** at Stage 5 exit (running complete `Package.Verify()` — type completeness, cross-linked edges, `BlockKind`/`Controls`, `OpParam`, `OpPhi`, `OpSelectN`, packed Go variadic `[]T` & same-package `OpCall` signatures, `ssa.BuildDomTree().VerifySSA()`, and single-live-memory-state `memCheck` — leaving `work` editable on failure). Standalone frozen-in / fresh-out entry points **`opt.Run(src, ...)`** and **`coro.Lower(src, ...)`** remain thin wrappers (`Derive → RunOn/LowerInto → Freeze`) for isolated tests and standalone tooling. Cross-package inlining (`inline.Run`) reads frozen callee bodies on demand from the L2 cache via `inline.BodyReader` (`func(sym string) (goir.Func, bool)`), gated strictly on `facts.InlineCandidate(sym)` and `goir.FuncBodyHash(callee) == cand.InlineBodyHash` so inlining consumes the exact same candidate set hashed into `ProgramFacts.SliceHash` while keeping Stage 3 `ipa` metadata-only. Registered `goir.Type` (addressed by `(pkg, TypeID)` so forward-declared handles survive arena growth), `goir.Func`, `goir.Block`, and `goir.Value` are returned exclusively as immutable value handles with `cmd/compile`-style `String()`/`LongString()` printing, `PkgPath()` is read-only, and `Summary()`/`SetSummary()` deep-isolate nested slices.
   - **Cross-Stage One-Way vs. Intra-Stage Recomputation**: Downstream stages never call back into upstream stages; however, **within a single stage** (e.g., inside Stage 4 `opt` after inlining), passes read lazily cached read-only `DomTree` and defensive-cloned `Loops` views on unchanged committed `Func`s, and recompute fresh snapshots on private cloned `*goir.FuncBuilder`s plus lightweight `Mem2Reg`/DCE cleanup as needed before the mid-end output is frozen at Stage 5 exit.
4. **Optimal Topological Pass Order**: Pure-metadata `ipa` runs **before** `opt`, so `opt` executes `Devirt/Inline` after Stage 1.5 entry specialization and then runs `Escape`, `Prove (BCE+NilElim)`, and `Loop Strip-Mining` on the final post-inline CFG.

---

## 2. Concrete Go IR & Analysis Definitions (Compile-Verified)

All IR data structures, opcodes, and object-oriented methods live directly in their target Go packages (verified by `go build`, `go vet`, and `var _ ssa.FuncView` / `var _ ssa.BlockView` compile-time interface assertions):

| Layer / Package | Source Definition | Imports (Strictly One-Way) | Highlights |
|---|---|---|---|
| **Bitvectors** (`internal/bitvec`) | [bv.go](../../internal/bitvec/bv.go) | *(stdlib only)* | Compact 32-bit-word `BitVec` (`Get`/`Set`/`Unset`/`Or`/`AndNot`/`Next`/`Bytes`, mirroring `cmd/compile/internal/bitvec`) shared across `ssa`, `coro`, and `liveness` |
| **Shared SSA Lib** (`internal/ssa`) | [ssa.go](../../internal/ssa/ssa.go), [dom.go](../../internal/ssa/dom.go), [check.go](../../internal/ssa/check.go), [loop.go](../../internal/ssa/loop.go), [live.go](../../internal/ssa/live.go), [coloring.go](../../internal/ssa/coloring.go) | `internal/bitvec` | Indexed read-only `FuncView` (`ValueMem` memory edges) & `BlockView` (`NumControls`/`Control`), `SparseSet`, per-worker scratch `Cache`, Cooper-Harvey-Kennedy `BuildDomTreeWithCache()` / `Dominates()` / atomic lock-free `ComputeFrontiers()` / `VerifySSA()` (0-pred entry check, edge symmetry, Phi/data/memory/control dominance), `Loop`, compact tracked-value `Liveness` (`bitvec.BitVec`, `ForEachLiveIn`/`ForEachLiveOut`) & compact `InterferenceGraph` (avoiding $O(B \cdot V)$ / $O(V^2)$ blowup on huge generated functions), and shared deterministic greedy graph coloring (`DefaultMaxColorNodes = 4096`, `ColorCoLive`, `ColorCompatible`) with $O(N)$ linear fallback |
| **Layer 1: GoIR** (`internal/goir`) | [op.go](../../internal/goir/op.go), [type.go](../../internal/goir/type.go), [value.go](../../internal/goir/value.go), [block.go](../../internal/goir/block.go), [func.go](../../internal/goir/func.go), [pkg.go](../../internal/goir/pkg.go), [summary.go](../../internal/goir/summary.go), [check.go](../../internal/goir/check.go), [print.go](../../internal/goir/print.go) | `directive`, `types`, `internal/ssa` | `cmd/compile/internal/ssa`-aligned arena-backed Go SSA: `(pkg, TypeID)`-backed `Type` (`Identical()`, `IsMemory()`, `IsTuple()`, Go identifier rules, Go-ABI struct tail padding, `AddHostStructType` for frontend `structs.HostLayout`, `AddArrayType`), lock-free `atomic.Pointer` lazy caching of `Func.DomTree()` and `Func.Loops()` on committed immutable functions (bypassed on mutable `FuncBuilder`), cross-linked `Edge{Block, Index}`, `BlockKind` (`BlockPlain`/`BlockIf`/`BlockSwitch`/`BlockRet`/`BlockExit`/`BlockUnreachable`) & `Controls`, `OpSelectN`, `MemoryArg()`, `*FuncBuilder` (`Param(i)`, `InitMem()`, memory-threading `AddCall` returning `(results, nextMem)`, `AddPhi`, atomic `SetBlock` & $O(E)$ in-place `KeepSucc`, live `View()`), `RawSummary.Digest()`, canonical semantic `FuncBodyHash()` (covering policy/features/sig/body independently of `Func.String()`), `checkFunc`/`memCheck`, canonical `String()`/`LongString()` printing, `Derive()`/`Freeze()` |
| **Stage 3: IPA** (`internal/ipa`) | [ipa.go](../../internal/ipa/ipa.go), [analyze.go](../../internal/ipa/analyze.go), [plan.go](../../internal/ipa/plan.go) | `internal/goir` | Fixed-point `Analyze` + frozen `ProgramFacts` (`Func(sym)` → `FuncFacts`, `PkgFacts(path)`, `ProgramCaps()`, `IfaceSlot(k)` → `IfaceSlotFacts`, typed zero-alloc `FactoryKey` + indexed `FactoryMethod()`, `InlineCandidate(sym)`, `EstimatedBytes()`, `PlanKey()`, `PlanCache`, `SliceHash(pkgPath)`), `EscapeSummary` |
| **Opt** (`internal/opt` + subpackages) | [compile.go](../../internal/opt/compile.go), [devirtualize.go](../../internal/opt/devirtualize/devirtualize.go), [inline.go](../../internal/opt/inline/inline.go), [pgo.go](../../internal/opt/inline/pgo.go), [prove.go](../../internal/opt/prove/prove.go), [preempt.go](../../internal/opt/preempt/preempt.go), [escape.go](../../internal/opt/escape/escape.go) | `directive`, `target`, `internal/ssa`, `internal/goir`, `internal/ipa`, `internal/rtcontract`, `internal/pgo` | Single-`Derive` / single-`Freeze` `opt.Run` (and shared-workspace `opt.RunOn`) pass driver (`DefaultPasses()`), `-d=checkir`, `LLGOSSAFUNC`, `-m` diagnostics, L2-backed `inline.BodyReader`, Go CPU pprof `-pgo` hot-edge inline budgets (`BindPGO` / `PGOInlineCostLimit`), audited runtime helper inlining (`ReadRuntimeBody`), modular `opt/{devirtualize,inline,prove,preempt,escape}` subpackages |
| **Lower** (`internal/lower` + subpackages) | [lower.go](../../internal/lower/lower.go), [typelayout.go](../../internal/lower/typelayout/typelayout.go), [reflectdata.go](../../internal/lower/reflectdata/reflectdata.go), [staticdata.go](../../internal/lower/staticdata/staticdata.go), [liveness.go](../../internal/lower/liveness/liveness.go), [gcshadow.go](../../internal/lower/gcshadow/gcshadow.go), [stack_slice.go](../../internal/lower/stack_slice.go), [dwarfgen.go](../../internal/lower/dwarfgen/dwarfgen.go), [intrinsics.go](../../internal/lower/target/intrinsics.go), [simd.go](../../internal/lower/simd/simd.go) | `directive`, `target`, `internal/bitvec`, `internal/ssa`, `internal/goir`, `internal/ipa`, `internal/lir`, `internal/rtcontract`, `internal/runtime/gc` | Monotonic lowering driver composing `typelayout` (incl. `LLVMNaturalAlign()` over-aligned struct padding), `reflectdata` (RTTI/deduplicated `rtti.gcdata.*`/EqHash/vtables), `staticdata` (globals/embeds/pkginit/`-ldflags -X`), Layer-2 `liveness` (`RootInput` → `Plan`, zero `goir` import), `gcshadow` (transitive `OpStackAlloc` shadow-range provenance & inline runtime hooks), bounded `<=4096 B` pointer-bearing stack `OpSliceMake`, `dwarfgen`, `target` (144 hardware intrinsics + `math.*` bodies), `simd` (full Go 1.27 `simd/archsimd` 462/462 ops), `swiftself_tls.go`, and `lower_conv_float.go` |
| **Layer 2: LIR** (`internal/lir`) | [type.go](../../internal/lir/type.go), [op.go](../../internal/lir/op.go), [func.go](../../internal/lir/func.go), [cgu.go](../../internal/lir/cgu.go), [check.go](../../internal/lir/check.go), [shard.go](../../internal/lir/shard.go) | `internal/ssa` | Pure physical SSA (`(cgu, TypeID)`-backed `PhysType`, `BlockKind` + `Controls`, `OpSelectN`, slim `FuncSpec`, `ParamSpec`, `Func` with write-once/idempotent `SetBlock` and `uint16` operand bounds, `Block`, `Value`, `Global` with `TLSModel`, full-width-checked `Reloc`, single-owner handoff `CGU`, deterministic hybrid `ShardCGU` + `ComputeHash`); zero Go/Coro/Defer ops; `cgu.Verify()` physical structural gate (type table, global/func/value TypeIDs, relocation bounds, `BlockKind` arity, landingpad unwind-only incoming edge purity, LLVM `BlockInvoke` normal-edge value dominance, `ssa.VerifySSA`) |

---

## 3. Stage 2: Canonical `goir` Construction & Runtime Policy

Executed package-parallel from frozen `*types.Package` + `*ast.File`/`*gotypes.Info` (which are dropped immediately once Stage 2 finishes):

1. **Generic Monomorphization**: Per-package concrete instantiations + canonical mangled names.
2. **`goir` SSA Construction**:
   - Embeds `//go:embed` static data blobs (`EmbedBlob`).
   - Preserves original source global initializers **without** applying entry-specific `-ldflags -X` string overrides (so L2 `Canonical goir` and `L2 RawSummary` stay 100% program-independent and shared across builds with different `-X` values; per-package `-X` overrides are applied in `staticdata`/`lower_ops.go` and folded into only the affected package's L3 `ObjectKey` via `dag.StringOverridesConfig` — wired end-to-end across `cmd/llgo`, `build`, `internal/dag`, and `internal/lower`).
   - Honors `-ldflags -k` (`GOEXPERIMENT=fieldtrack`), `AsmGlobalDefs` (assembly `GLOBL` symbols), and `-gcflags -d=converthash=qy` saturating float→uint conversion semantics.
   - Represents Go function values (`CallConvGo`) in memory as a single pointer-storage word (`*runtime.funcval`, size `WordSize`, align `WordSize`, `HasPointers=true`, matching official Go `unsafe.Sizeof(func())`, `struct { F func(); B byte }`, and `func → any → func` / `reflect` ABI; calls may still split code and closure env in SSA).
   - Evaluates array/array-pointer LHS index expressions before nil dereference checks, emits per-loop range-over-func yield state machine guards (`internal/goir/build_rangefunc.go`, marking `runtime.rtRangeFuncPanic` `AttrNoReturn` so traps never taint callers as suspending and reducing `rangegen.go` RSS, `#3576`, `#3583`), preserves `//go:uintptrescapes` keepalives across `defer`, `go`, and promoted method-expression wrappers (`#3576`), and propagates `PolicyNoInterface` (`//go:nointerface`, `#3577`).
   - Carries `//llgointernal:tls` / `//llgointernal:gls` via `goir.Global.Storage`.
3. **Centralized Compiling-Runtime Policy (`pkg.Policy()`)**:
   - `pkg.Policy().SuppressLoopPreempt()`: disables loop back-edge preemption checks inside `runtime`, `internal/runtime/maps`, and `internal/runtime/atomic` (matching Go's `-+` rule so internal spinlocks & SwissMap probe loops never yield mid-critical-section or infect stdlib into coroutines).
   - `pkg.Policy().SkipCrossPkgInline()` & `pkg.Policy().SeedAllFuncsInReach()` for `runtime`.
4. **Base `Mem2Reg` + Constant Folding / Simple DCE**: Produces clean canonical SSA without cross-package assumptions.
5. **Emit Frozen `L2 RawSummary` (Codec v9 / Digest v16, `#3591`, `#3596`)**: Per-function local call edges, raw local suspend/safepoint/alloc (`LocalAlloc`) flags, structural loop/spin/exit classifications ([preempt_bounds.go](../../internal/goir/preempt_bounds.go), [preempt_loop.go](../../internal/goir/preempt_loop.go), [preempt_spin.go](../../internal/goir/preempt_spin.go), [preempt_exit.go](../../internal/goir/preempt_exit.go)), parametric callback & closure-factory bindings ([summary_param.go](../../internal/goir/summary_param.go), [summary_factory.go](../../internal/goir/summary_factory.go)), whole-program unexported func/interface global read/write summaries ([summary_globals.go](../../internal/goir/summary_globals.go)), `NoInterface` flags (`#3577`), default-on misannotation validation (`LLGO0170`–`LLGO0173`, [validate_misannotation.go](../../internal/goir/validate_misannotation.go), `#3596`), small-function candidate IR bodies, local escape summaries, factory-return concrete types, and concrete interface conversions.

---

## 4. Stage 3: Pure-Metadata Whole-Program IPA (`internal/ipa`)

Runs a fast fixed-point over `[]*goir.RawSummary` **without mutating any IR** ([internal/ipa/ipa.go](../../internal/ipa/ipa.go)):
- Stage 2 records package imports, assembly roots, data/method-table references, ordered initializer definitions/uses and effects, and local reflection and runtime capabilities. `goir.RawSummary.Digest()` is stored in the L2 index. Missing reachability metadata conservatively retains initialization and method tables.
- `ipa.ProgramFacts.PkgFacts(path)` reports package and initializer reachability, purity, pruned statement indices, the ordered foreign initializer calls emitted by this package, and the effective keep-all-safe-stdlib (`KeepAllSafeStd` / `IsSharedStdPkg(path)`) decision. Initializer indices refer to that package's canonical statement order. **Unified Shared-Stdlib De-Specialization Contract**: when `IsSharedStdPkg(path)` is `true`, Stage 4–6 codegen and `ComputeSliceHash` consume the **exact same entry-independent conservative query set** — `IfaceSlotForPkg(path, slot)` returns empty (no entry-specific monomorphic/bimorphic devirtualization or closed-world interface escape specialization), `FactoryMethodForPkg(path, call, slot)` returns `("", false)`, `NeedsAllMethodTablesForPkg(path)` returns `true`, and interface calls inside that package conservatively set `MaySuspend = true, MaySafepoint = true` (propagated transitively backward across direct callers in $O(V + E)$ time). A shared package reuses one compiled L3 `.o` across entries whenever **all consumed direct-callee call facts and other codegen inputs (such as `HasCCallback` and build configuration) match** (the standard case when the full safe-stdlib dependency closure is listed in `KeepAllSafeStd` and whole-program codegen flags match); if a shared package directly calls a non-shared package whose resolved `FuncFacts` change across entries, or a whole-program flag such as `HasCCallback` changes, `ComputeSliceHash` invalidates that shared package automatically to keep calling conventions and GC safepoints sound, while user packages still receive full closed-world specialization (verified by [formal_cache_test.go](../../internal/ipa/formal_cache_test.go) and [formal_model_test.go](../../internal/dag/formal_model_test.go)).
- `ProgramCaps().NeedsAllMethodTables()` covers reflection and dynamic interface assertions. Lower passes `!facts.NeedsAllMethodTablesForPkg(pkgPath)` to `reflectdata.Options.PruneMethodTables` and package-local skip/statement decisions to `staticdata.Options`. Ordinary non-shared package slices record the resulting method-table decision. The CGU that emits entry startup consumes `ProgramCaps().RuntimeInitFlags` for allocator, concurrency, argument and panic setup and keys that choice through `dag.StartupConfig`. The full fixed point derives these flags from reachable functions and initializers.
- **Reachability**: Dead-code pruning starting from `main.main`, `init`, `//export`, `//go:wasmexport`, `C.`/`stdcall.` exported bodies, and `SeedAllFuncsInReach` runtime hooks.
- **Exact `MaySuspend`, Structural Taint Elimination, `MaySafepoint` / `IsPureLeaf`, `hasActiveGoSpawn`, & Dead-`MemProfile` Closures (`#3534`, `#3555`, `#3558`, `#3583`, `#3591`)**: Proves minimal suspending set (honoring `FlagNonBlock` on non-blocking channel/`select` ops in `ipa.ValueMaySuspend`, `#3555`, and treating `AttrNoReturn` runtime panic/fatal traps such as `runtime.rtRangeFuncPanic` as non-suspending, `#3583`) and pure-leaf functions needing zero GC shadow frames and eligible for `FlagNoUnwind`.
  - **Structural Whole-Program `MaySuspend` Precision & Default-On Contract Verification (`#3591`, `#3596`, zero stdlib allowlists, plan codec v18)**:
    - *Loop & atomic-spin classification* ([preempt_bounds.go](../../internal/goir/preempt_bounds.go), [preempt_loop.go](../../internal/goir/preempt_loop.go), [preempt_spin.go](../../internal/goir/preempt_spin.go), [preempt_exit.go](../../internal/goir/preempt_exit.go), [analyze_atomic.go](../../internal/ipa/analyze_atomic.go)): structurally non-spinning terminating loops use non-suspending `FlagNonBlock` polls while infinite, irreducible, and external/atomic spin loops retain suspending polls. `preempt_spin.go` inspects all control-flow-relevant conditional branches inside loops (catching atomic continue/CAS-flag spins while preserving 1-block pure-atomic side-effect diamonds and load-compute-CAS retries), and `preempt_exit.go` requires exact address-matched stores or exit-address-touching calls.
    - *Whole-program unexported globals, parametric callbacks & closure factories* ([summary_globals.go](../../internal/goir/summary_globals.go), [summary_factory.go](../../internal/goir/summary_factory.go), [summary_param.go](../../internal/goir/summary_param.go), [analyze_maysuspend.go](../../internal/ipa/analyze_maysuspend.go), [analyze_param_iface.go](../../internal/ipa/analyze_param_iface.go)): resolves unexported func/interface global immutability across the whole program (disqualifying globals written via reachable cross-package `//go:linkname` or generic instantiations while resolving immutable globals and dead unexported hooks), solves `ParamSuspendMask` and closure-factory return bindings (including `iter.Seq` range-over-func), refines parametric interface receivers across forwarding/widening/promoted methods, and honors `AttrNonSuspendingIndirect` on runtime signal handlers.
    - *100% Soundness, Closed-World Verification & Provenance*: `sync.Mutex`/`sync.RWMutex` lock acquisition remains genuinely `MaySuspend=true` (no short-mutex nosuspend shortcut, while `Mutex.Unlock`/`unlockSlow` remain provably non-suspending via load-compute-CAS + `Semrelease` + `AttrNoReturn` fatal). [maysuspend_explain.go](../../internal/ipa/maysuspend_explain.go) provides `ipa.ExplainMaySuspend` shortest-path provenance chains, locked down by [maysuspend_soundness_test.go](../../internal/ipa/maysuspend_soundness_test.go) and [maysuspend_precision_test.go](../../internal/ipa/maysuspend_precision_test.go). [internal/ipa/verify.go](../../internal/ipa/verify.go) wires `ipa.AnalyzeChecked` as the default-on whole-program gate (`LLGO0176`–`LLGO0179`), while [internal/ipa/attrs.go](../../internal/ipa/attrs.go) provides `LocalAlloc`/`MayAlloc` propagation and `ipa.ExplainFuncAttrs`/`AssertFuncAttrs`/`AttrReport.Assert` (`NoSuspend`, `NoAlloc`, `NoEscape`, `NoPanic`, `NoSafepoint`, `PureLeaf`) backing `llgo ir -attrs`/`-attrs-all`/`-check-attrs` (`#3596`). Whole-program facts also track `UsesPanicOnFault` (`#3595`) and `!UsesGoSpawn` (`#3598`) for C-interop fast-path gating.
  - In [internal/ipa/analyze_preempt.go](../../internal/ipa/analyze_preempt.go) (`#3558`), `isPureStdIntrinsic` recognizes pure-leaf hardware stdlib intrinsics (`math.*`, `math/bits.*`, `internal/abi.NoEscape`, `internal/runtime/sys.*`), and `hasActiveGoSpawn()` computes a coupled least fixed point over `(activeFuncs, activeVisibleTypes)` so dead speculative reflection methods cannot self-seed loop preemption when `go` is never actively spawned. In [internal/ipa/analyze_memprofile.go](../../internal/ipa/analyze_memprofile.go) (`#3534`), closed-world builds prove when `runtime.MemProfile` / `runtime.pprof_memProfileInternal` are unreachable from outside `runtime` to prune all allocation/sweep profiling hooks and static tables. Any function containing an unresolved indirect call through a function value (`FuncSummary.HasIndirectCall == true`) conservatively propagates `MaySafepoint = true` and `MaySuspend = true` (disqualifying `IsPureLeaf`), and any function that may panic locally (`FuncSummary.UsesPanic == true` via `goir.IsLocalPanicValue`) is likewise excluded from `IsPureLeaf` so callers never attach `FlagNoUnwind` across a panicking leaf.
- **Closed-World RTA Concrete Types & Modular Factory-Return Map**: Populates `IfaceSlotFacts` (1-target monomorphic and 2-target bimorphic guarded WPD) plus `FactoryMethod` (e.g., `crypto/sha256.New() -> *Digest`).
- **Escape Summaries & Closed-World Interface Meet**: Publishes each reachable function's normalized `goir.LocalEscape` summary (`ParamEscapes`, `ParamReadOnly` via `ReadOnlyParamMask` for cross-package zero-copy `[]byte(s)`, `ParamAliasesReturn`, `HasExactReturnSlots`, & per-return-slot `ParamAliasesReturnSlot` via `RetSlotParamMasks` with conservative fallback to `true` for all non-negative return slots when only coarse `RetAliasParamMask` is available, `EnvFieldEscapes`) and computes the sound closed-world lattice meet (`meetEscape`) across all live concrete implementations of each interface method slot (falling back to conservative `Known()==false` for missing/unreachable functions, open-world slots, and shared-stdlib slots; `internal/opt/escape` applies these summaries against SSA call arguments) — all hashed into `RawSummary.Digest()` and callers' `ComputeSliceHash`.
- **Exact Assumption-Closure Cache Digest (`facts.ComputeSliceHash(pkgSummary, buildConfigSalt)`)**:
  - Stage 1 (`L1 ExportData`) and Stage 2 (`Canonical goir.Package` + `L2 RawSummary`) are **program-independent** and 100% shared across all binaries/tests.
  - Stage 4–7 outputs (`.o`/`.bc`) depend on closed-world facts and are keyed by **`ProgramFacts.SliceHash(pkgPath)`**, which hashes **every whole-program assumption consumed when compiling `pkgPath`**:
    1. Each own function's resolved `FuncFacts` (`Reachable`, `MaySuspend`, `MaySafepoint`, `IsPureLeaf`, `Escape`);
    2. Every direct callee's `FuncFacts`, `InlineBodyHash` (when `InlineCandidate == true`), and matched `FactoryMethod` edges (keyed by typed `FactoryKey` and resolved through pre-built bidirectional call/slot adjacency indexes using adaptive smaller-side intersection bounded by $O(\sum_{c \in C} \min(\deg(c), |S|) + \sum_{s \in S} \min(\deg(s), |C|))$, avoiding both $|C| \times |S|$ scans on sparse maps and full global fan-in scans on popular slots), **closed transitively across all cross-package inline candidates** (so `p.Run -> inlined q.Wrap -> r.Step` hashes `q.Wrap`'s body digest AND `r.Step`'s `MaySuspend`/`MaySafepoint`/`Escape` facts and interface slots);
    3. Every `IfaceSlotFacts` (monomorphic/bimorphic target names, escape summary, AND the full `FuncFacts` of every resolved monomorphic/bimorphic target — also transitively expanded if inlineable) across all direct and inline-introduced `IfaceCallSlots`;
    4. Package-level `PkgFacts` (reachability, init pruning/order, `KeepAllSafeStd`), `ProgramCaps().NeedsAllMethodTables()`, `HasCCallback`, and `buildConfigSalt` (`Target`, `OptLevel`, `CoroMode`, `GCModeCaps`, etc.). `ProgramCaps().RuntimeInitFlags` is excluded from ordinary dependency `SliceHash` and applied only to the entry startup CGU via `dag.StartupConfig`.
  - **Cross-Test-Binary Soundness (`a.test` vs. `b.test` sharing `p`)**: Verified by [internal/ipa/ipa_test.go](../../internal/ipa/ipa_test.go) — if `a.test` and `a2.test` agree on all assumptions consumed by `p`, `SliceHash("p")` matches and L3 `.o` is safely reused; if `b.test` introduces a second implementation `B` for `p`'s interface slot (invalidating monomorphic devirt to `A.M`), `SliceHash("p")` changes automatically so `b.test` shares L1/L2 canonical GoIR while compiling a distinct Stage 4–7 `.o`.

---

## 5. Single-Pass Forward Optimization (`internal/opt` + `devirtualize` / `inline` / `prove` / `preempt` / `escape`)

Orchestrated by [internal/opt/compile.go](../../internal/opt/compile.go) using a `cmd/compile/internal/ssa/compile.go`-style `Pass` table (`DefaultPasses()` order: `devirtualize` → `inline` → `devirtualize-post-inline` → `prove` → `preempt` → `escape`), optional per-pass `-d=checkir` verification, `LLGOSSAFUNC=<sym>` textual dumps, `-m` / `-d=prove` diagnostics, and reusable per-worker `ssa.Cache` scratch buffers. Consumes frozen `*goir.Package` + frozen `*ipa.ProgramFacts` (package-parallel) and executes in **strict forward order — every pass runs once, never revisited**:

1. **`internal/opt/devirtualize` (RTA + Factory + Guarded WPD Lowering)**:
   - Consumes `facts.IfaceSlotForPkg(pkgPath, k)` and `facts.FactoryMethodForPkg(pkgPath, call, k)` (automatically opting out on `IsSharedStdPkg(pkgPath)` packages).
   - Rewrites closed-world monomorphic and factory targets into static `OpCall` with a nil-interface guard (`OpIfaceType` + `OpNilCheck`, elided when the receiver is provably non-nil from concrete `OpMakeIface`) and receiver unboxing (`OpIfaceData<*T>` + `OpLoad<T>` for non-pointer value receivers in both monomorphic and bimorphic fast paths).
   - Lowers guarded 1–2 target devirtualization directly into explicit control flow (`if dynType == @targetType { unbox; call @target } else { indirect }` with branch weights) so backend emitters need **no duplicate CGU-level WPD target table**; ThinLTO WPD (when enabled) attaches metadata only on remaining indirect calls.
   - Supports **higher-order static-callback specialization (`MaySuspendWithStaticParams`)** for helpers such as `sort.Slice`, `slices.SortFunc`, and iterators when bound to proven non-suspending callbacks, publishing synthesized `$spec.*` facts onto `pkg.SetDerivedFuncFacts` / `opts.SpecFacts` (using shared `goir.IsLocalSafepointValue`) so downstream `escape` and `coro` do not fall back to conservative unknown-function assumptions.
2. **Unified `internal/opt/inline` (Intra-, Cross-Package, PGO Hot-Edge, Runtime-Helper & Local-Closure Inlining) + `devirtualize-post-inline`**:
   - Unified cost-model inliner (`DefaultMaxCost = 80`, matching `cmd/compile/internal/inline`, with up to 3 bounded bottom-up rounds for thin wrappers such as `sha256.New -> internal.New` and `slices.Grow`) reading imported frozen callee bodies on demand from the L2 cache via `inline.BodyReader`, gated on `facts.InlineCandidate(sym)` and `goir.FuncBodyHash(callee) == cand.InlineBodyHash`. Refuses `PolicyNoInline`, `PolicyUintptrEscapes`, and cross-`//go:nowritebarrier*` policy mismatches whenever the callee contains write-barrier-eligible operations (`#3573`).
   - **Go CPU pprof `-pgo` Hot-Edge Inlining (`#3569`, [internal/pgo/pgo.go](../../internal/pgo/pgo.go), [internal/opt/inline/pgo.go](../../internal/opt/inline/pgo.go))**: Parses gzipped or raw Go `pprof` CPU protobuf profiles in pure stdlib Go, canonicalizes caller/callee edges (`caller -> callee` and `caller:line -> callee`), and raises inline budgets up to `DefaultHotMaxCost` (`4x` default) for hot call edges via build-scoped `BindPGO(spec, prof)` and `PGOInlineCostLimit` (folding the profile SHA-256 into L3 codegen cache keys while strictly preserving `//go:noinline`, `//go:uintptrescapes`, recursion guards, and cold-path discipline).
   - **Cold `OpPanic` Budget Exclusion & Selective Runtime Helper Inlining (`#3537`)**: Excludes cold `OpPanic`-dominated blocks from inline cost budgets so panic-guarded fast paths remain inlineable, and selectively inlines small audited runtime hot leaf helpers via `ReadRuntimeBody` ([internal/opt/inline/runtime_inline.go](../../internal/opt/inline/runtime_inline.go), erasing unexported runtime pointer types cleanly to `unsafe.Pointer`).
   - **Known-Local Closure Unwrapping & Acyclic Defer Helper Inlining (`#3560`, `#3576`, `#3580`)**: [internal/opt/inline/closure.go](../../internal/opt/inline/closure.go) resolves indirect calls to known local `OpMakeClosure` / `OpFuncAddr` targets, unwraps named-func `OpConvert`/`OpPhi` wrappers for `0.00 allocs/op` `iter.Seq` closure inlining (`#3576`), elides dead `OpMakeClosure` allocations under same-ABI func casts, and substitutes captured values directly. [internal/opt/inline/defer_inline.go](../../internal/opt/inline/defer_inline.go) (`#3580`) inlines safe intra-package non-recovering acyclic defer helpers into defer-free non-loop callers.
   - Immediately after inlining, `devirtualize-post-inline` (`IfaceOnly: true`) resolves concrete `OpMakeIface` receivers exposed across inlined factory wrappers.
3. **Single `internal/opt/prove` (Poset-Based BCE, `NilCheck` Elim & AutoVec Slice-Header Forwarding, `#3558`)**:
   - Uses `fn.DomTree()` and `fn.Loops()` induction variables (mirroring `cmd/compile/internal/ssa/prove.go` and `poset.go`) to prove bounds/subslice checks and non-nil invariants across post-inline code (tagging provably non-nil `OpLoad`, `OpStore`, `OpIfaceCall`, and `OpCallIndirect` with `FlagNonNil`).
   - **`OpSliceMake` + Closure-Captured AutoVec BCE (`#3558`)**: [internal/opt/prove/slice_load.go](../../internal/opt/prove/slice_load.go) tracks dominating loads of pointer-free-element slice/string headers (including closure-captured `[]byte`/`[]float32` cells) across alias-free regions and pure scalar-element-store loops to forward redundant reloads and eliminate inner-loop bounds checks for LLVM auto-vectorization.
4. **Single `internal/opt/preempt` (Loop Strip-Mining & Cooperative Preemption Selection, `#3529`, `#3558`, `#3580`, `#3591`)**:
   - Hoists `OpPreemptCheck` out of tight countable and trip-counter loops ([internal/opt/preempt/stripmine.go](../../internal/opt/preempt/stripmine.go): `stripModeCounted` and `stripModeCounter`, 65,536-iteration default / 4,096 large-body chunk `> 64` SSA values), preserves LLVM auto-vectorization on branchy counted loops, emits non-suspending `FlagNonBlock` polls for any reachable function with `!BaseMaySuspend()` (including closure-factory loops in [internal/opt/preempt/select.go](../../internal/opt/preempt/select.go), `#3591`), and leaves proven pure-leaf inner loops safepoint-free when `hasActiveGoSpawn()` is false (`#3558`).
5. **Single `internal/opt/escape` (Post-Inline Escape & Zero-Alloc Ceiling Passes, `#3560`, `#3576`, `#3580`)**: Runs once with complete post-inline, post-devirt, interprocedural `FuncFacts.Escape()` + `IfaceSlotFacts.Escape()` visibility, consulting `SpecFacts`/`DerivedFuncFacts` for `$spec.*` clones (honoring `internal/abi.NoEscape` and `#cgo noescape`, emitting Go-compatible `-m`/`-m=2` diagnostics, with refined escape precision for non-blocking `OpChanSelect`, `unsafe.Slice`, `OpCallIndirect` env-escape checks, and non-suspending static `OpDeferPush`, `#3576`):
   - Enforces **cross-suspend native-stack safety** ([internal/opt/escape/suspend.go](../../internal/opt/escape/suspend.go), formally proved in `verify/lean/Escape.lean`): when `lookupFuncFacts` reports `MaySuspend()` is true, allocations whose derived addresses survive across a suspending site (or reside in a suspending loop) stay/promote directly to `OpHeapAlloc` (preserving `FlagNoScan`);
   - Promotes non-escaping heap allocations and `MakeSlice` backing arrays to stack allocas with strict safety caps (**64 KiB** max single object/slice, **128 KiB** cumulative per-function budget), routes large non-escaping buffers (`>= 16 KiB`) to **Per-G LIFO Data Side-Stack (`dstack`)**, and routes small non-escaping maps (`<= 8` entries / `<= 2048 B`) to **stack-allocated SwissMap**;
   - **Zero-Alloc Ceiling Transformations (`#3560`, `#3580`)**:
     - **Defer-Capture Closure Unboxing (`#3580`)** ([internal/opt/escape/defer_unbox.go](../../internal/opt/escape/defer_unbox.go)): unboxes single-use `OpDeferPush` closures by prepending captures as direct callee parameters and recording shifted `DerivedFuncFacts`, eliminating closure heap allocations and unlocking inline `$deferState` local embedding;
     - **Read-Only Struct `OpAlloc` Scalarization** ([internal/opt/escape/scalarize.go](../../internal/opt/escape/scalarize.go)): eliminates single-dominating-store or zero-init non-escaping read-only struct `OpAlloc`s via SSA field projections;
     - **Cold `OpAlloc` & Closure Sinking** ([internal/opt/escape/sink_alloc.go](../../internal/opt/escape/sink_alloc.go), [internal/opt/escape/sink_closure.go](../../internal/opt/escape/sink_closure.go)): sinks cold-only entry allocations and closure constructions off hot paths onto the dominating cold branch;
     - **Zero-Alloc `abi.NoEscape` Trimming** ([internal/opt/escape/trim_noescape.go](../../internal/opt/escape/trim_noescape.go)): trims redundant `OpAlloc` loads/wrappers around `abi.NoEscape` calls (e.g. `sync.Map` fast paths);
     - **Read-Only Closure Capture By-Value Promotion** ([internal/opt/escape/closure_byval.go](../../internal/opt/escape/closure_byval.go)): promotes read-only captured cells to by-value closure environment fields, avoiding heap cell allocations.
   - Tags `FlagNoScan` and computes exact `NoCapture` parameter masks (`ParamAttr`).
6. **Hardware Intrinsics, Full Go 1.27 SIMD Parity & Pure-Go LIR FMV (`#3549`, `#3561`, `#3563`, `#3570`)**:
   - Target-aware hardware intrinsics (144 entries across `math`, `math/bits`, `sync/atomic`, `internal/runtime/atomic`, `internal/bytealg`, and `internal/runtime/maps` AES) lower in `internal/lower/target/intrinsics.go` (including standalone LLVM intrinsic function bodies for `math.*` via `TryLowerStdIntrinsicBody` so indirect/interface/`reflect.Call` uses execute the same hardware instruction as direct calls, `#3561`).
   - Full Go 1.27 `simd/archsimd` parity (`462/462` op ratchet checks in [decl_coverage_test.go](../../internal/lower/simd/decl_coverage_test.go), 0 tracked gaps: `1615/1615` `amd64`, `443/443` `arm64`, `352/352` `wasm`, plus `336/336` portable `simd` via pure-stdlib [internal/midway](../../internal/midway/rewrite.go), `#3563`) lowers vectors and wrapper types (`simd/internal/bridge`) directly to native LLVM vectors in [internal/lower/simd/simd.go](../../internal/lower/simd/simd.go) with native 16B/32B/64B alignment, guard-page-safe `Load*Part` lowering via `llvm.masked.load` (`#3570`), checked shuffle/lane bounds (`runtime.panicSimdImm` + IPA `MayPanic`), and pure-Go Layer-2 LIR FMV ([internal/llvmfmv/fmv.go](../../internal/llvmfmv/fmv.go), [internal/llvmfmv/x86_wide.go](../../internal/llvmfmv/x86_wide.go)) assigning x86-64 256/512-bit wide-vector signature target-feature floors (`+avx` / `+avx,+avx512f`) and `LinkOnceODR` narrow-to-wide transfer adapters. Verified by `-O2` AVX2/AVX-512/NEON instruction and zero-allocation gates ([internal/llvmfmv/fmv_perf_gate_test.go](../../internal/llvmfmv/fmv_perf_gate_test.go)) and executable `test/simd` suites.

*(Concurrency lowering — `internal/coro` — runs immediately after `opt.RunOn`; see [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md).)*

---

## 6. Stage 6: Monotonic Lowering (`internal/lower` + `reflectdata` / `staticdata` / `liveness` / `dwarfgen`) → Layer 2 `internal/lir`

Transforms `Coro goir` into frozen `*lir.CGU` ([internal/lir/cgu.go](../../internal/lir/cgu.go)) via strictly ordered, non-overlapping sub-steps orchestrated by [internal/lower/lower.go](../../internal/lower/lower.go):

- **6.1 Go Data, `internal/lower/reflectdata`, `internal/lower/staticdata`, Bounded Stack Pointer Slices, Over-Aligned Struct Padding, Large-Aggregate Lowering, GLS & Interop Lowering**: Target- & Go-version-accurate RTTI (`reflectdata`: Go 1.24–1.27+ descriptors, content-addressed `rtti.gcdata.*` bitmap deduplication `#3568`, **compact RTTI lowering `#3593`** deduplicating shared memory/scalar/string/interface `rtti.eq.*`/`rtti.hash.*` helpers across pointer and regular-memory types, emitting minimal `LinkOnceODR` + `VisHidden` GC-only descriptors `<= 56 B` with zero `$fields`/`typelinks` for synthesized `$deferState`/`$deferNode` structs, pruning unexported non-live methods under `KeepMethodMetadata`, omitting `//go:nointerface` methods `#3577`, marking `rtti.thunk` forwarding calls `FlagNoInline`, and packing 8-byte indirection slots before 1-byte `abi.Name` payloads; incomparable SIMD map keys & indirect storage for `Align() > wordSize` `#3563`), `staticdata` (globals, `//go:embed`, `pkginit`, and wired package-local `-ldflags -X` string global overrides via `staticdata.Options.StringOverrides` so L2 stays shared), **over-aligned LLVM struct natural-alignment padding** (`PhysType.LLVMNaturalAlign()` in [internal/lir/type.go](../../internal/lir/type.go) + `lowerStructMemType` in [internal/lower/typelayout/typelayout.go](../../internal/lower/typelayout/typelayout.go), emitting explicit trailing `[N x i8]` padding and aligned field packing whenever Go struct/field alignment exceeds LLVM member natural alignment — e.g. 64B-aligned `runtime.gcZeroSentinel` and full `1024 B` `runtime.zeroVal`, `#3572`), **pointer-bearing stack `OpSliceMake` promotion & over-aligned stack slots** ([internal/lower/stack_slice.go](../../internal/lower/stack_slice.go), [internal/lower/entry_slots.go](../../internal/lower/entry_slots.go), `#3568`: bounded `<= 4096 B` `FlagDStack` backing arrays for `[]any`/`[]*T`/`[]string`/pointer structs with tiled `rtti.llgo.slice.<hash>` GC bitmaps registered in `ShadowFrame.Ranges`, zero-reinitialized via `OpMemset`, and `lir.EncodeAlignFlag(align)` on all `align > wordSize` stack slots), **by-address large-aggregate lowering** (aggregates above `lower.MaxScalarAggregateBytes = 64` — e.g. large structs/arrays such as `[4096]uint64` — MUST lower via `OpGEP`/`OpFieldPtr` + `OpMemcpy`/`OpMemmove`/`OpMemset` + `sret`/`byval` rather than oversized by-value SSA aggregates in signatures, loads/stores, phis, selects, or calls; enforced via production `(*lir.CGU).VerifyAggregateLimit(lower.MaxScalarAggregateBytes)` in `lower.Run` and exercised by [agg_shape_formal_test.go](../../internal/lower/agg_shape_formal_test.go)), **type-specialized SwissMap fast paths** (`fast32`/`fast64`/`faststr`/`fastptr` + `<=128B` direct access, bypassed when `Align() > wordSize`), `slice`/`string`/`iface`/`closure` (`*funcval` + `swiftself` + aligned closure env start offset), `chan`/`select`, `//llgointernal:gls` per-goroutine slot lowering, uniform `atomic` ops, full Go 1.27 `simd/archsimd` lowering (`internal/lower/simd`, `#3563`, `#3570`), **amd64 float-to-int lowering** ([internal/lower/lower_conv_float.go](../../internal/lower/lower_conv_float.go), `#3562`, matching Go `gc`'s SSE `CVTTSS2SI`/`CVTTSD2SI` exact bit-for-bit behavior while using `llvm.fptosi.sat`/`llvm.fptoui.sat` on arm64/portable targets), and `nosuspend` guard sinking.
- **6.2 C & C++ Interop Lowering**: Physical `cabi` classification (`internal/backend/llvm/cabi`: `aapcs64`, `sysv_x64`, `win64`, `abi32`) into `sret`/`byval`/register-split signatures; direct promoted/auto-deref C variadic forwarding ([internal/goir/build_call_cvariadic.go](../../internal/goir/build_call_cvariadic.go), `#3568`); freestanding Wasm C-call gating via `Target.IsFreestanding()` in [internal/lower/cgo_call.go](../../internal/lower/cgo_call.go) (`#3568`, emitting direct `nounwind` variadic calls without `inCSince`/`exitsyscall`/DWARF landingpads); `//llgointernal:tls` lowering to `lir.Global.TLSModel`; per-site epoch-token `CFence` split for blocking `ForeignCall`s (excluding `IsNoCFenceC`, `IsAllowlistedNonBlockingC`, `#cgo nocallback`, and closed-world 0-callback programs where `facts.HasCCallback() == false` and `!PluginHostOpenWorld`, `#3561`); **fast C-call boundaries (`#3598`, [internal/lower/cgo_call.go](../../internal/lower/cgo_call.go), [internal/lower/cgo_funcval.go](../../internal/lower/cgo_funcval.go))**: statically elides `m.cState`/`exitsyscall` barriers when closed-world IPA proves `!UsesGoSpawn`, `!HasCCallback`, `!PluginHostOpenWorld`, `!LoopPreemptActive`, `!IsSharedStdPkg`, non-`runtime`, and stackless executable mode (guarded by `runtime.rtNoGoSpawn`, retaining GC keepAlives and defer landingpads), and emits the Linux `sys_membarrier` / Windows `FlushProcessWriteBuffers` asymmetric 2-word `(m.cState, m.cSlow)` fast path using `lir.OpFence` `FlagSingleThread` (`fence syncscope("singlethread") seq_cst`) on 64-bit Linux/Windows multi-goroutine builds; **IPA-proven pure-leaf C-callback zero-guard fast path (`#3595`, [internal/lower/cgo_callback.go](../../internal/lower/cgo_callback.go), [internal/lower/cgo_callback_leaf.go](../../internal/lower/cgo_callback_leaf.go))**: exported C-ABI symbols keep `cgocallbackEnter(0)`/`Exit`/`Unwind` (`expectInC=0`), while internal Go→C callback trampolines select `cbGuardZeroDirect` (zero guards/shadow frames/EH/TLS reload), `cbGuardZeroColdTrap` (zero normal-path guards, cold traps routed to `__llgo.ctrap.<sym>` executing `cgocallbackEnter(1)`/`Unwind`), or `cbGuardFull` with default-on `cgocallbackEnter(1)` (`expectInC=1`) runtime fail-fast detection. Every `invoke` inside a fast-path `in_c_since = 1` region MUST unwind through a dedicated exit-C landingpad that clears `in_c_since` and reacquires `P` if `sysmon` detached `M` **before** entering Go `defer`/catch code (so cooperative STW never mistakes an unwinding Go thread for a parked C call).
- **6.3 Defer, Post-Coro Non-Nil & Exception Lowering (`#3537`, `#3593`)**: Open-Coded Defer bitmasks + acyclic DWARF `invoke`/`landingpad` (or SJLJ / Windows SEH on non-DWARF targets), **shared defer landingpad blocks** (`getSharedDeferLPad` in [internal/lower/lower_defer.go](../../internal/lower/lower_defer.go), `#3593`), **post-coro dominator-tree non-nil elimination** ([internal/lower/lower_nilcheck.go](../../internal/lower/lower_nilcheck.go), `#3593`), and cold panic block weights + `Cold`/`MinSize` attributes on pure-panic helpers ([internal/lower/cold_panic.go](../../internal/lower/cold_panic.go), `#3537`, `#3593`).
- **6.4 `GCModeCaps`-Driven Precise GC, Runtime Write-Barrier Separation, Size/WB Opts & `swiftself %tls` Lowering (`internal/lower/liveness`, `internal/lower/gcshadow`, `lower_wb_opt.go`, `entry_slots_opt.go`, `swiftself_tls.go`)**:
  - Consults active `profile.Caps()` (skips shadow roots and/or write barriers for profiles that do not require them).
  - Inserts hybrid Yuasa+Dijkstra write barriers reusing dominating `%tls` (`tls + offset` for `mcache`/`m`), separating explicit `//go:nowritebarrier` / `//go:nowritebarrierrec` (`goir.PolicyNoWriteBarrier`) from `//go:nosplit` inside `package runtime` (`#3573`): mutator-side `//go:nosplit` runtime heap mutations (`sudog`, channel `waitq`, `select`, per-P timer heaps, semaphores) keep hybrid write barriers guarded by the inline active-mark fast-path check ([inline_hooks.go](../../internal/lower/gcshadow/inline_hooks.go)), while only `//go:nowritebarrier*` GC/WB/STW/allocator/cframe/runqueue/EH functions suppress write barriers. In [internal/lower/lower_wb_opt.go](../../internal/lower/lower_wb_opt.go) (`#3593`), lowering elides write barriers on static/non-heap stores into fresh allocations, fresh maps, static-only local temporaries, and untouched `pkg.init` entry globals, coalesces multi-store fresh-alloc barriers into one trailing `gcWriteBarrierRange`, and outlines cold/init/high-WB non-loop write barriers.
  - Runs [internal/lower/liveness/liveness.go](../../internal/lower/liveness/liveness.go) strictly on Layer-2 `lir` (backed by `internal/ssa` and `internal/bitvec`, zero `goir` import): `lower` supplies `RootInput{GCRoots, BaseOf, Safepoints, KeepAlives}` (distinguishing Go heap `PhysPtr`s from raw C `PhysPtr`s, collapsing interior-pointer / `GEP` / single-base `PHI`/`Select` aliases onto one base root, and anchoring `KeepAlive`/`uintptrescapes` lifetimes exclusively on non-`OpPhi` concrete instructions; `OpPhi` anchors in `Safepoints`/`KeepAlives` are explicitly rejected at entry), and `Analyze` returns `Plan{ShadowSlots, ValueSlot, Maps[sp]{LivePtrs, Bindings}}` specifying both the compact GC bitmap and the exact `(Slot, Value)` bindings to spill at every safepoint while reusing slots for non-overlapping roots and shrink-wrapping `gcPush`/`gcPop` off non-safepoint fast paths. In [internal/lower/entry_slots_opt.go](../../internal/lower/entry_slots_opt.go), [internal/lower/gcshadow/range_liveness.go](../../internal/lower/gcshadow/range_liveness.go), [internal/lower/gcshadow/phi_sync.go](../../internal/lower/gcshadow/phi_sync.go), [internal/lower/gcshadow/regions_ranges.go](../../internal/lower/gcshadow/regions_ranges.go), and [internal/lower/gcshadow/opt.go](../../internal/lower/gcshadow/opt.go) (`#3568`, `#3593`), entry-block `OpStackAlloc` provenance propagates transitively through aggregate/address/phi ops with backward safepoint reachability, single-body `bChildDone` large-aggregate `OpLoad` slots coalesce with matching synchronous `sret` call slots (pruning redundant prologue zeroing on full-overwrite `StackRange` slots), and unified cross-block `dynamicNSlots` dataflow performs `OpPhi` edge translation and cold-predecessor slot/range syncs.
  - Runs [internal/lower/swiftself_tls.go](../../internal/lower/swiftself_tls.go) (`#3559`, RSS-optimized in `#3568` by releasing `bySym` before rewriting `cgu.Funcs` and clearing completed `shadowJobs[idx].meta` in `lower.go`) on 64-bit native-TLS targets to append trailing `ptr swiftself nonnull dereferenceable(64) %tls` (ARM64 `x20` / AMD64 `r13`) to every non-entry `CCGo` function, lowering `runtime.tlsPtr()` and `OpSymAddr("runtime.gTLS")` directly onto `%tls` with zero OS-TLS lookup inside Go functions.
- **6.5 `internal/lower/dwarfgen`, `lower` Cleanup Invariants & `cgu.VerifyAndFreeze()` Structural Gate**: Emits DWARF debug metadata via [internal/lower/dwarfgen/dwarfgen.go](../../internal/lower/dwarfgen/dwarfgen.go) and returns one verified, frozen package-level `*lir.CGU` (constructed by single-owner `lower`, validated and sealed via `VerifyAndFreeze()` before handoff; codegen lazily plans large package CGUs with `lir.PlanShards` and materializes only L3-miss shards via `lir.MaterializeShard`). Responsibilities are cleanly separated so generic `internal/lir` never hardcodes Go runtime symbol protocols:
  - **`internal/lower` (Enforced Cleanup Invariants)**: Owns emitting **balanced GC shadow-stack frames (`gcPush`/`gcPop`) along every function exit path** (both normal `ret` and every exceptional `landingpad` → `ret`/`resume` exit) and **balanced C-exit transitions** (clearing `in_c_since` and reacquiring `P` if detached) on unwind edges leaving active C-call regions.
  - **`lir.CGU.Verify()` (Enforced Structural Gate)**: Generic physical LIR structural gate asserting valid physical type table (exact fixed storage widths per scalar `PhysKind` with target-specific alignment rules, `PhysPtr` width matching `CGU.AddrSize`, positive scalar-element `PhysVec` lanes for `simd/archsimd`, array multiplication overflow, and struct layout size bounds), valid global/func/value `TypeID`s, full-width relocation bounds within each global object, valid `FuncSpec`, valid `BlockKind` arity/controls, landingpad incoming-edge purity (every predecessor of an `OpLandingPad` block MUST be a `BlockInvoke` unwind edge), LLVM `BlockInvoke` normal-edge value dominance (invoke return values are defined ONLY along the normal edge, never on unwind paths), and `ssa.VerifySSA`.

### 6.6 Single Source of Truth for Compiler Contracts *(Implemented, `#3505`)*

To eliminate drift across GoIR summary construction, optimization, lowering, and backend code emission, shared contract tables live in single authoritative packages:

- **C-Call Safety & DWARF EH Policy**: [directive/safety.go](../../directive/safety.go) is the sole source of truth for `IsAllowlistedNonBlockingC` and `IsNoCFenceC`, and `(*target.Spec).UsesDwarfEH()` is the sole DWARF EH target predicate. Duplicated local tables were removed so `_setjmpex`, `__vfork`, `__siglongjmp`, `llgo_setjmp`, `savectx`, and allowlisted libc helpers stay uniform across all lowering paths.
- **Unified `internal/rtcontract` Closed-World Registry & Intrinsic Catalog (`#3596`, `#3598`)**: [internal/rtcontract/rtcontract.go](../../internal/rtcontract/rtcontract.go) (`SymAttr` bitmasks), [internal/rtcontract/contract_types.go](../../internal/rtcontract/contract_types.go), `registry_*.go` (**2,122** closed-world `package runtime` symbol contracts across 9 dimensions, including `runtime.osAsymBarrier` and `runtime.rtCallWinVoid0`), and [internal/rtcontract/intrinsics.go](../../internal/rtcontract/intrinsics.go) (**144** target-aware hardware intrinsics including `sync/atomic.*`, `internal/runtime/atomic.*`, `math.*`, `math/bits.*`, `internal/bytealg.*`, `internal/runtime/maps` AES, and `runtime.linuxSigreturnPtr`):
  - **1:1 AST Parity Gate**: [TestHardwareIntrinsicParityWithRTContract](../../internal/lower/target/intrinsics_parity_test.go) mechanically checks 1:1 AST parity between `internal/rtcontract` and [internal/lower/target/intrinsics.go](../../internal/lower/target/intrinsics.go);
  - **WordSize-Gated 64-Bit Atomics**: 64-bit stdlib atomic intrinsics require `WordSize == 8` so 32-bit targets preserve out-of-line alignment panic checks;
  - **Accurate `IsNoPanicDecl`, `AttrNoReturn` Non-Suspension & `AttrNonSuspendingIndirect` (`#3583`, `#3591`)**: [internal/goir/build_summary.go](../../internal/goir/build_summary.go) queries `rtcontract.IsNoPanicDecl(sym, wordSize)` (and `rtcontract.NoPanicRuntimeSyms()` unifies `goir.NonPanicRuntimeSyms()` and `lower.NoUnwindRuntimeCalls()`), preventing false `MayPanic` marking on bodyless `sync/atomic.*`, `runtime.print*`, and read-only assembly declarations (`memequal*`, `internal/bytealg.*`, `internal/runtime/maps.memHash*`); `AttrNoReturn` traps (including `runtime.rtRangeFuncPanic`, `#3583`) never propagate `MaySuspend`, and `AttrNonSuspendingIndirect` marks runtime signal chain handlers (`#3591`);
  - **ABI Offset Hygiene**: Lowering hooks ([internal/lower/gcshadow/inline_hooks.go](../../internal/lower/gcshadow/inline_hooks.go)) read `gc.CoroFrameABI.StateOffset` and `gc.TLSLayout.SuspFrameOffset` directly instead of hardcoded word multiples;
  - **Default-On Misannotation Diagnostics (`LLGO0170`–`LLGO0176`), Closed-World `package runtime` Verifier (`LLGO0177`–`LLGO0179`), Attribute Assertions & Directive Consolidation (`#3596`, `#3600`)**:
    - `LLGO0170`–`LLGO0173` ([internal/goir/validate_misannotation.go](../../internal/goir/validate_misannotation.go)): rejects `//llgo:nonblocking` on non-external Go functions/methods/`init()`/generics/`//export` (`LLGO0170`), callback-taking external C/stdcall declarations (`LLGO0171`), and known blocking/waiting/lock/reentrant OS/libc/Win32 symbols (`LLGO0172`, with 13 audited `package runtime` substrate exemptions in `internal/rtcontract`), and rejects direct blocking channel/suspend ops or uncontracted `runtime.rtPublishLeafFrame` calls inside `//go:nosplit` (`LLGO0173`);
    - `LLGO0174`–`LLGO0175` ([internal/lower/wb_verify.go](../../internal/lower/wb_verify.go)): default-on compile-time LIR call-graph verifier enforcing `//go:nowritebarrier` (`LLGO0174`) and `//go:nowritebarrierrec` (`LLGO0175`, respecting `//go:yeswritebarrierrec` and audited runtime boundaries);
    - `LLGO0176`–`LLGO0179` ([internal/ipa/verify.go](../../internal/ipa/verify.go)): `ipa.AnalyzeChecked` rejects `//go:nosplit` functions transitively reaching `MaySuspend` (`LLGO0176`, with `ExplainMaySuspend` provenance chains), fails closed on any unlisted `package runtime` symbol (`LLGO0177`), and verifies both upper-bound soundness (`LLGO0178`) and lower-bound anti-regression (`LLGO0179`) across all 9 dimensions (`MaySuspend`, `Alloc`, `Safepoint`, `Escape/ReadOnly`, `Panic/NoReturn`, `MemEffect/WB`, `Cold/Inline`, `LowerIntrinsic/PureLeaf`, `Boundary/NoTLS/HasAtomic`), audited across 19 OS/arch/wasm/bare-metal configurations in [internal/audit/rtcontract_audit_test.go](../../internal/audit/rtcontract_audit_test.go);
    - User-facing attribute inspection and assertions via `ipa.ExplainFuncAttrs` / `ipa.AssertFuncAttrs` / `AttrReport.Assert` ([internal/ipa/attrs.go](../../internal/ipa/attrs.go)) wired into `llgo ir -attrs` / `-attrs-all` / `-check-attrs` ([cmd/llgo/attrs.go](../../cmd/llgo/attrs.go), [internal/dag/driver_attrs.go](../../internal/dag/driver_attrs.go));
    - Single-source `directive/` consolidation of `//go:nowritebarrier`, `//go:nowritebarrierrec`, `//go:yeswritebarrierrec`, and `//go:systemstack` guarded by [internal/audit/directive_single_source_audit_test.go](../../internal/audit/directive_single_source_audit_test.go) (`#3600`).

### 6.7 Hot-Path Codegen Ceiling Design *(Implemented, `#3508`, `#3537`, `#3559`)*

- **Register-Pinned `64 B` `swiftself %tls` & Cold TLS Sinking (`#3508`, `#3559`)**:
  - In [internal/lower/gcshadow/lpad.go](../../internal/lower/gcshadow/lpad.go), `selectSharedTLSBlock` avoids merging a cold shadow-stack region's `pushBlock` with disjoint `existingTLSBlocks` via `domLCA` (sharing TLS handles only when one block already dominates the other).
  - `#3559` superseded `#3508`'s Darwin `preserve_mostcc` cold-TLS helper (`__llgo.tls.cold.<sym>`, now retired) by passing `&runtime.gTLS` in a register-pinned LLVM `ptr swiftself nonnull dereferenceable(64) %tls` parameter (ARM64 `x20` / AMD64 `r13`) across every non-entry `CCGo` function on 64-bit native-TLS targets, eliminating OS-TLS lookups inside Go code completely.
- **Runtime Subsystem-Affinity Sharding (`#3508`)**: [internal/lir/shard_affinity.go](../../internal/lir/shard_affinity.go) deterministically groups `package runtime` functions across 5 hot subsystem buckets (channels/select/`rtMutex`/sema; scheduler/runq/coro; GC/alloc/mcache/mark/sweep; netpoll/timers/sysmon; maps/slices/strings/hashing) while distributing remaining symbols across remaining shards. This preserves L3 deterministic content hashes while allowing LLVM `-O2` to inline intra-subsystem hot helpers.
- **Branch Probability Hints, Cold-Panic Inline Budget & Runtime Helper Inlining (`#3508`, `#3537`)**: Coroutine lowering tags `isSusp` (`tls.suspFrame != nil`) checks with `goir.FlagUnlikely`, LLVM lowers `lir.FlagLikely`/`lir.FlagUnlikely` to `@llvm.expect.i1`, [internal/opt/inline/inline.go](../../internal/opt/inline/inline.go) excludes cold `OpPanic` paths from inline cost budgets, [internal/lower/cold_panic.go](../../internal/lower/cold_panic.go) tags cold panic branches, and [internal/opt/inline/runtime_inline.go](../../internal/opt/inline/runtime_inline.go) selectively inlines small audited runtime hot leaf hooks (`sync.Pool` / `procPin` paths).
- **Channel Zeroing & Multi-Pointer Write Barrier Trimming (`#3508`)**: [internal/lower/lower_chan.go](../../internal/lower/lower_chan.go) omits the redundant pre-call `OpMemset` in `lowerChanRecv` whenever `gcshadow` already zeroes the slot (or when neither shadow roots nor write barriers are enabled); [internal/lower/lower_wb.go](../../internal/lower/lower_wb.go) folds pre-Yuasa and post-Dijkstra `runtime.gcWriteBarrierRange` calls on multi-pointer and large pointer-bearing aggregate heap stores under a single `FlagUnlikely` GC-marking guard in non-cold functions so the uncontended fast path executes one check and zero calls.

### 6.8 Frontend Single-Parse AST Reuse *(Implemented, `#3509`)*

[internal/dag/driver_frontend.go](../../internal/dag/driver_frontend.go) unifies source reading and AST/directive parsing via `parseNodeGoFiles` and retains the entry package's `FileSet`, `ParsedFile` slice (AST + directives + diagnostics), and raw bytes across entry specialization whenever `!specRes.Changed()`. Untouched entry files flow straight into type-checking and GoIR emission without a second disk read or AST parse; when `specRes.Changed()` is true, pre-parsed files are discarded so rewritten overlays and synthesized helpers parse fresh (see [07-build-dag-cache-toolchain.md](./07-build-dag-cache-toolchain.md)).

---

## 7. End-to-End Textual SSA Format Samples (`Go` → `goir` → Post-`coro` `goir` → `lir`)

### Source Go Function

```go
package demo

import "unsafe"

//llgo:cdecl
type CmpFunc func(a, b unsafe.Pointer) int32

//go:linkname cBsearch C.bsearch
func cBsearch(key, base unsafe.Pointer, nel, width uintptr, cmp CmpFunc) unsafe.Pointer

func FindAfterRecv(ch <-chan int32, arr []int32, cmp CmpFunc) (found int32) {
    defer func() {
        if recover() != nil {
            found = -1
        }
    }()
    k := <-ch
    p := cBsearch(unsafe.Pointer(&k), unsafe.Pointer(&arr[0]), uintptr(len(arr)), 4, cmp)
    if p != nil {
        return *(*int32)(p)
    }
    return 0
}
```

### Layer 1: `goir` (Output of Stage 4 `opt`)

```text
; ProgramFacts: MaySuspend=true, MaySafepoint=true, Escape(arr)=NoEscape
func @demo.FindAfterRecv(ch: <-chan int32, arr: []int32, cmp: cdecl func(ptr,ptr)i32) -> (found: i32)
  entry(m0: mem):
    %found = alloc i32, zeroinit, name="found", m0                 ; -> m1
    %k     = alloc i32, nozero,   name="k",     m1                 ; -> m2
    %dp, m3 = defer.push @demo.FindAfterRecv$defer0(%found), m2
    %v, %ok, m4 = chan.recv ch, m3                                 ; [suspend-site #1]
    m5 = store %k, %v, m4
    %len = slice.len arr
    m6 = bounds.check 0 < %len, m5
    %base = slice.ptr arr
    %p, m7 = foreign.call cdecl @bsearch(%k, %base, %len, 4:u64, cmp), flags=[CWrapSafe], m6
    %nonnil = cmp.ne %p, nil
    br %nonnil, bb_hit(m7), bb_miss(m7)

  bb_hit(m8: mem):
    %val, m9 = load i32, %p, m8
    m10 = store %found, %val, m9
    br bb_ret(m10)

  bb_miss(m11: mem):
    m12 = store %found, 0:i32, m11
    br bb_ret(m12)

  bb_ret(m13: mem):
    m14 = defer.run %dp, m13
    %ret, m15 = load i32, %found, m14
    ret %ret, m15
```

### Stage 5: Post-`coro` `goir` (`ModeStackless`, Converged 2-Symbol ABI; skipped in `ModeStackful`/`ModePthread`)

Under the 2-symbol ABI, callees preserve their exact Go signatures and signal suspension strictly through `tls.suspFrame`. On 64-bit native-TLS targets, `internal/lower/swiftself_tls.go` (`#3559`) passes `&runtime.gTLS` in a trailing `ptr swiftself nonnull dereferenceable(64) %tls` parameter (ARM64 `x20` / AMD64 `r13`) across every non-entry Go function, eliminating `@runtime.tlsPtr()` calls completely; on 32-bit/Wasm targets, lowering hoists at most one dominating TLS handle per function. Small `<= 64 B` `$deferState` structs stay stack-allocated on the fast path and embed inline inside `F$frame` on suspension (`#3560`), while larger `$deferState` structs promote lazily on the cold suspend edge.

```text
; Pre-splitting defer desugaring (internal/coro/defer.go):
;   OpDeferPush/OpDeferRun in suspending functions lower BEFORE splitting into a
;   heap-backed $deferState struct (compact bitmask+args for acyclic defers, or
;   dynamic LIFO linked list of $deferNode$k entries when any push is loop-resident),
;   inline pop-before-call LIFO drain on normal return (OpDeferRun removed so
;   suspending defers split cleanly), and b0 OpDeferPush registering package-private
;   $deferUnwind / $resumeUnwind helpers so Stage 6 retains unwind landingpads.
;
; Precise frame (eligible for Per-G cframe <= 512B): pointers packed first -> PtrData=48, PtrBitmap=0b111001
type %frame.FindAfterRecv = struct {
    child:   ptr  @0   ; [GC ptr] child frame
    resume:  u64  @8   ; [non-GC] package-private resume PC (@demo.FindAfterRecv$resume)
    state:   i32  @16  ; [non-GC] state ID (1 = after chan.recv)
    flags:   u32  @20  ; [non-GC]
    st:      ptr  @24  ; [GC ptr] *demo.FindAfterRecv$deferState (mask + captured defer args)
    found:   ptr  @32  ; [GC ptr] promoted heap *int32 (captured by defer across suspend)
    arr_ptr: ptr  @40  ; [GC ptr] live slice.ptr across suspend-site #1
    arr_len: i64  @48  ; [non-GC]
    cmp:     ptr  @56  ; [non-GC] bare cdecl fn ptr
} ; size=64, align=8 (%k is post-suspend only -> stays on native stack, omitted from frame)

; 1. Single public Go symbol: initial calls ONLY (zero coroutine-dispatch entry check, zero stolen
;    (tls, frame) param regs, 100% reducible hot loops, per-site direct spill on cold suspend edge).
func @demo.FindAfterRecv(ch: <-chan int32, arr: []int32, cmp: ptr) -> i32
  entry(m0: mem):
    %st, m1    = heap.alloc %demo.FindAfterRecv$deferState, m0     ; zero-init active defer mask + args
    m2         = defer.push @demo.FindAfterRecv$deferUnwind(%st), m1 ; unwind-only handler (skipped on normal/suspend ret)
    %found, m3 = heap.alloc i32, zeroinit, name="found", m2        ; promoted cross-suspend defer-captured local
    %k, m4     = alloc i32, nozero,   name="k",     m3             ; post-suspend stack local
    ; ... store %found into %st.a0_0 and set bit 0 in %st.mask0 ...
    %tls   = tls.ptr                                               ; single hoisted dominating TLS base
    %v, %ok, m5 = call @runtime.chanRecv(ch), m4                   ; exact Go signature; suspension via tls.suspFrame
    %child, m6 = load ptr, (field_ptr %tls, tls.suspFrame), m5     ; 1 L1 load (invariant: nil on normal return)
    %susp  = cmp.ne %child, nil
    br %susp, bb_suspend_1(m6), bb_after_recv(%v, m6)

  bb_suspend_1(m7: mem):                                           ; [cold] lazy alloc only on real park
    ; GC root invariant: keep tls.suspFrame == %child non-nil across coro.alloc_frame so any GC triggered
    ; inside the allocation slow path traces %child -> spilled Go roots; overwrite tls.suspFrame ONLY after %f.child is stored.
    %f, m8 = coro.alloc_frame 64, @rtti.frame.FindAfterRecv, m7
    m9  = store.field %f.child, %child, m8
    m10 = store.field %f.st, %st, m9                               ; spills *deferState so $resume owns remaining defers
    ; ... save ONLY values live at site #1: %found, arr_ptr, arr_len, cmp,
    ;     state=1, resume=@demo.FindAfterRecv$resume (%k is dead across site #1 -> not spilled) ...
    ; ... atomically replace tls.suspFrame = %f (scheduler moves g.rootFrame = tls.suspFrame FIRST, then clears tls.suspFrame = nil) ...
    ret undef:i32, m10                                             ; normal Ret does NOT invoke $deferUnwind

  bb_after_recv(%val: i32, m11: mem):                              ; continues to store %k, bsearch, and inline pop-before-call LIFO drain on %st
    ; ...

; 2. Single package-private resume function (merges F$rescoro + F$resume; never part of cross-pkg ABI).
;    Returns 0 (CoroDone: all defers finished, *ret_out written iff ret_out != nil, tls.suspFrame == nil;
;    link holder unlinks & frees frame) or 1 (CoroSuspended: frame.child / frame.state updated in-place --
;    incl. suspending defers -- tls.suspFrame == nil, *ret_out NOT written, frame NOT freed).
;    Optimization level follows the post-suspend hotness policy in Proposal 03 section 3.1 (never tagged
;    [cold, minsize] merely from !HasLoopSuspend() if post-suspend code contains loops or heavy work).
func internal @demo.FindAfterRecv$resume(tls: ptr, frame: ptr, ret_out: ptr) -> i32
  entry(m0: mem):
    %st, m1 = load.field frame.st, m0
    m2 = defer.push @demo.FindAfterRecv$resumeUnwind(tls, frame, %st), m1 ; unwind: unlink+free child, clear tls.suspFrame, call $deferUnwind(%st)
    ; dispatch on frame.state (site #1: resume existing frame.child into lexical stack &ret_slot)
    %ret_slot, m3 = alloc { i32, i1 }, nozero, m2                  ; valid ONLY across child.resume -> read on status==0
    %child, m4 = load.field frame.child, m3
    %child_fn, m5 = load.field %child.resume, m4
    %status, m6 = call.indirect [FlagDirectCall] %child_fn(tls, %child, %ret_slot), m5 ; Stage 6 emits BlockInvoke -> $resumeUnwind on unwind
    %resusp = cmp.ne %status, 0:i32
    br %resusp, bb_resuspend(m6), bb_child_done(m6)

  bb_resuspend(m7: mem):                                           ; child hit another suspend point -> keep frame.state/child
    ret 1:i32, m7                                                  ; DO NOT read %ret_slot, DO NOT run defer, DO NOT free frame

  bb_child_done(m8: mem):                                          ; child completed (status==0); %ret_slot holds final value
    m9  = store.field frame.child, nil, m8                         ; 1. unlink finished child FIRST (zero reachable-freed-slot window)
    m10 = call @runtime.coroFreeFrame(%child), m9                  ; 2. free cframe slot SECOND (no-op for GC-heap frames)
    %v, %ok, m11 = load { i32, i1 }, %ret_slot, m10                ; 3. sole valid read window for %ret_slot
    ; ... reload site #1 values (%st, %found, arr_ptr, arr_len, cmp), run bsearch + inline pop-before-call LIFO drain on %st
    ;     (pop each defer before calling; if a defer suspends, split cleanly & return 1 without writing *ret_out;
    ;     on panic, Stage 6 unwinds into $resumeUnwind -> $deferUnwind(%st)),
    ;     write *ret_out iff ret_out != nil ONLY after all defers finish, return 0 (link holder unlinks & frees frame; tls.suspFrame == nil) ...
```

### Layer 2: `lir` (Output of Stage 6 `lower` — Sole Backend Input)

```text
; runtime.tlsState single-cache-line layout (64-bit, 64 B total, Proposal 03 §4.9):
;   gcFrame @0, suspFrame @8, m @16, curG @24, closureCtx @32, p @40, mcache @48, preemptFlag @56
; On 64-bit native-TLS targets (#3559), %tls arrives directly as a trailing
; `ptr swiftself nonnull dereferenceable(64)` register parameter (ARM64 x20 / AMD64 r13)
; rather than via an explicit `@runtime.tlsPtr()` call; 32-bit/Wasm targets retain the hoisted lookup.
; Public Go ABI MUST preserve the full 3-word slice header (%arr_p, %arr_l, %arr_c) for independent
; direct callers and reflect.Call; %arr_c is unused after entry and omitted from %frame.FindAfterRecv.
; FuncSpec{Sym: "demo.FindAfterRecv", Sig: Go(ptr,ptr,i64,i64,ptr)->i32, Linkage: External, Attr: PreserveFP}
global internal @demo.bsearch.1$site : i32 = 0                     ; per-site 4B epoch token

func external @demo.FindAfterRecv(
    %ch: ptr, %arr_p: ptr, %arr_l: i64, %arr_c: i64, %cmp: ptr
) -> i32 {
  entry:
    %eh_slot      = stack.alloc [64 x i8], align 8
    %gc_slot      = stack.alloc { ptr, i32, i32, ptr }, align 8    ; 1 live GC root slot
    %ex_root_slot = stack.alloc { ptr, i32, i32, ptr }, align 8    ; temp shadow slot for unwind payload handoff
    %found        = stack.alloc i32, align 4
    %k            = stack.alloc i32, align 4
    store i32 0, %found
    %tls          = call ptr @runtime.tlsPtr() [nounwind]          ; hoisted ONCE in entry; reused across chanRecv, gcPush, C-call & unwind
    ; ... chanRecv call + load (field_ptr %tls, tls.suspFrame) + cold suspend omitted ...

  bb_call_c:
    ; Reuses dominating %tls from entry (zero duplicate @runtime.tlsPtr() calls).
    store ptr %arr_p, (gep %gc_slot, 16)
    call @runtime.gcPush1(%tls, %gc_slot) [nounwind]               ; shrink-wrapped precise root

    ; Verified CFence fast-path guard (verify/lean/CFenceEpoch.lean):
    ; SATURATED (0xFFFF_FFFF) never wraps and permanently forces the cold fenced path.
    %s      = atomic.load seq_cst i32, @demo.bsearch.1$site
    %tok    = atomic.load seq_cst i32, @__llgo_cfence_safe_token
    %unsat  = icmp ne %tok, 0xFFFFFFFF:i32
    %eq_tok = icmp eq %s, %tok
    %ok     = and i1 %unsat, %eq_tok
    br %ok, bb_c_fast, bb_c_cold [likely]                          ; 0 setjmp for safe .so/.a

  bb_c_fast:
    %m = load ptr, (field_ptr %tls, tls.m)                         ; offset 16 (after gcFrame @0, suspFrame @8)
    ; Reference SC single-state-word protocol (internal/runtime/gc/stw_model_test.go):
    ;   m.cState: 0=Go, 1=InC, 2=DetachedSysmon, 3=DetachedSTW, 4=DetachedBoth, 5=GCIdle.
    atomic.store seq_cst i32 1, (gep %m, 0)                        ; m.cState = cInC
    %p1 = invoke cdecl ptr @bsearch(%k, %arr_p, %arr_l, 4:i64, %cmp)
            to bb_c_fast_exit unwind bb_c_fast_unwind

  bb_c_fast_exit:
    ; Single SC CAS(cInC -> cGo) atomically arbitrates BOTH sysmon P-retake and STW confirmation.
    %ok_exit = atomic.cmpxchg seq_cst (gep %m, 0), 1:i32 -> 0:i32
    br %ok_exit, bb_c_join, bb_exit_slow [likely]

  bb_exit_slow:                                                    ; [cold] STW confirmed or sysmon detached M on normal C return
    ; Wait for STW completion and reacquire P before executing Go code; any returned Go heap
    ; pointer remains rooted in oldHolder/tempRoot across exitsyscall (internal/runtime/gc/stw_model_test.go).
    call @runtime.exitsyscall(%tls, %m) [nounwind]
    br bb_c_join

  bb_c_fast_unwind:
    %ex_fast = landingpad @__llgo_eh_personality catch-all
    ; Do NOT clear tls.suspFrame yet: M is still in cInC (STW may have confirmed M in C, or
    ; slow path has not yet reacquired P). Clear tls.suspFrame only at bb_c_unwind_handoff!
    ; Invariant 3 (Scanner Observation Completeness):
    ;   - Precondition established by C->Go callbacks: while holding P (after exiting cInC),
    ;     the callback allocates the panic/return payload and registers `oldHolder` BEFORE
    ;     re-entering `cInC` to unwind/return through C frames.
    ;   - The runtime exception struct begins with `_Unwind_Exception` before `val`, so LIR
    ;     calls runtime-owned `@runtime.ehPayloadData(%ex_fast)` (never a hardcoded byte offset)
    ;     to extract the GC-traceable Go heap pointer `ex.val.data` into `%ex_root_slot`, while
    ;     keeping `oldHolder` rooted until AFTER `CAS(cInC -> cGo)` / `exitsyscall` succeeds.
    %ex_data = call ptr @runtime.ehPayloadData(%ex_fast) [nounwind]
    store ptr %ex_data, (gep %ex_root_slot, 16)
    call @runtime.gcPush1(%tls, %ex_root_slot) [nounwind]
    %ok_unw = atomic.cmpxchg seq_cst (gep %m, 0), 1:i32 -> 0:i32
    br %ok_unw, bb_c_unwind_handoff, bb_c_unwind_slow [likely]

  bb_c_unwind_slow:                                                ; [cold] STW confirmed or sysmon detached M
    call @runtime.exitsyscall(%tls, %m) [nounwind]                 ; wait STW & reacquire P; both oldHolder & %ex_root_slot rooted
    br bb_c_unwind_handoff

  bb_c_unwind_handoff:
    ; AFTER exiting cInC & STW (M holds P again) and BEFORE any Go defer runs:
    ; clear tls.suspFrame, then publish GC-scanned %eh_slot BEFORE releasing oldHolder & popping %ex_root_slot.
    store ptr null, (field_ptr %tls, tls.suspFrame)                ; offset 8: safe post-handoff clear before Go defer
    call @__llgo_eh_enter_lpad(%eh_slot, %ex_fast) [nounwind]
    call @runtime.gcPop(%tls, %ex_root_slot) [nounwind]            ; pops temp root only; outer %gc_slot stays live!
    br bb_lpad

  bb_c_cold:
    ; $cfence executes the same single-state-word CAS & payload rooting internally before rethrowing
    %p2 = invoke go ptr @demo.bsearch.1$cfence(%k, %arr_p, %arr_l, 4:i64, %cmp)
            to bb_c_join unwind bb_c_cold_unwind

  bb_c_cold_unwind:
    %ex_cold = landingpad @__llgo_eh_personality catch-all
    ; Safe to clear tls.suspFrame here: $cfence already exited cInC, waited for STW, and reacquired P before rethrowing.
    store ptr null, (field_ptr %tls, tls.suspFrame)                ; offset 8: clear tls.suspFrame before any deferred Go call
    call @__llgo_eh_enter_lpad(%eh_slot, %ex_cold) [nounwind]
    br bb_lpad

  bb_c_join:
    %p = phi ptr [ %p1, bb_c_fast_exit ], [ %p1, bb_exit_slow ], [ %p2, bb_c_cold ]
    call @runtime.gcPop(%tls, %gc_slot) [nounwind]
    ; ... open-coded defer + ret ...

  bb_lpad:
    ; Internal-continuing landingpad (verify/lean/Defer.lean): outer %gc_slot MUST remain
    ; active (depth == 1) while deferred Go calls run; %gc_slot is popped ONLY on true frame exit.
    call @demo.FindAfterRecv$defer0(%found)                        ; safe: M holds P, STW clear & %gc_slot is live
    call @__llgo_eh_end_catch(%eh_slot)
    call @runtime.gcPop(%tls, %gc_slot) [nounwind]                 ; MUST unwind shadow frame on every true exit
    %rv = load i32, %found
    ret %rv
}
```

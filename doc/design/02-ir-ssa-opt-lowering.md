# Proposal 02: Two-Tier SSA IR (`goir` / `lir`), Shared `internal/ssa`, `ipa` & Zero-Backtracking Lowering

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [01-frontend-directives-cgo.md](./01-frontend-directives-cgo.md)  
> **Pipeline Stages**: Stage 2 (`goir`), Stage 3 (`ipa`), Stage 4 (`devirtualize` / `inline` / `escape` / `prove` / `opt`), Stage 6 (`reflectdata` / `staticdata` / `liveness` / `dwarfgen` / `lower` → `lir`)  
> **Packages**: `internal/bitvec`, `internal/ssa`, `internal/goir`, `internal/ipa`, `internal/devirtualize`, `internal/inline`, `internal/escape`, `internal/prove`, `internal/opt`, `internal/reflectdata`, `internal/staticdata`, `internal/liveness`, `internal/dwarfgen`, `internal/lower`, `internal/lir`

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
| **Stage 4: Opt** (`internal/opt` + subpackages) | [compile.go](../../internal/opt/compile.go), [devirtualize.go](../../internal/devirtualize/devirtualize.go), [inline.go](../../internal/inline/inline.go), [escape.go](../../internal/escape/escape.go), [prove.go](../../internal/prove/prove.go) | `directive`, `target`, `internal/ssa`, `internal/goir`, `internal/ipa` | Single-`Derive` / single-`Freeze` `opt.Run` pass driver (`DefaultPasses()`), `-d=checkir`, `LLGOSSAFUNC`, `-m` diagnostics, L2-backed `inline.BodyReader` cross-package body lookup, modular `devirtualize` / `inline` / `escape` / `prove` packages |
| **Stage 6: Lower** (`internal/lower` + subpackages) | [lower.go](../../internal/lower/lower.go), [reflectdata.go](../../internal/reflectdata/reflectdata.go), [staticdata.go](../../internal/staticdata/staticdata.go), [liveness.go](../../internal/liveness/liveness.go), [dwarfgen.go](../../internal/dwarfgen/dwarfgen.go) | `directive`, `target`, `internal/bitvec`, `internal/ssa`, `internal/goir`, `internal/ipa`, `internal/lir`, `internal/runtime/gc` | Monotonic lowering driver composing `reflectdata` (RTTI/EqHash/vtables), `staticdata` (globals/embeds/pkginit), Layer-2 `liveness` (`RootInput{GCRoots, BaseOf, Safepoints, KeepAlives}` → `Plan{ShadowSlots, ValueSlot, Maps[sp]{LivePtrs, Bindings}}`, zero `goir` import), and `dwarfgen` |
| **Layer 2: LIR** (`internal/lir`) | [type.go](../../internal/lir/type.go), [op.go](../../internal/lir/op.go), [func.go](../../internal/lir/func.go), [cgu.go](../../internal/lir/cgu.go), [check.go](../../internal/lir/check.go), [shard.go](../../internal/lir/shard.go) | `internal/ssa` | Pure physical SSA (`(cgu, TypeID)`-backed `PhysType`, `BlockKind` + `Controls`, `OpSelectN`, slim `FuncSpec`, `ParamSpec`, `Func` with write-once/idempotent `SetBlock` and `uint16` operand bounds, `Block`, `Value`, `Global` with `TLSModel`, full-width-checked `Reloc`, single-owner handoff `CGU`, deterministic hybrid `ShardCGU` + `ComputeHash`); zero Go/Coro/Defer ops; `cgu.Verify()` physical structural gate (type table, global/func/value TypeIDs, relocation bounds, `BlockKind` arity, landingpad unwind-only incoming edge purity, LLVM `BlockInvoke` normal-edge value dominance, `ssa.VerifySSA`) |

---

## 3. Stage 2: Canonical `goir` Construction & Runtime Policy

Executed package-parallel from frozen `*types.Package` + `*ast.File`/`*gotypes.Info` (which are dropped immediately once Stage 2 finishes):

1. **Generic Monomorphization**: Per-package concrete instantiations + canonical mangled names.
2. **`goir` SSA Construction**:
   - Embeds `//go:embed` static data blobs (`EmbedBlob`).
   - Preserves original source global initializers **without** applying entry-specific `-ldflags -X` string overrides (so L2 `Canonical goir` and `L2 RawSummary` stay 100% program-independent and shared across builds with different `-X` values; per-package `-X` overrides are applied in Stage 6.1 `staticdata` and folded into only the affected package's L3 `ObjectKey` via `dag.StringOverridesConfig` — Phase 0 CLI/Stage 6.1 wiring pending).
   - Honors `-ldflags -k` (`GOEXPERIMENT=fieldtrack`), `AsmGlobalDefs` (assembly `GLOBL` symbols), and `-gcflags -d=converthash=qy` saturating float→uint conversion semantics.
   - Represents Go function values (`CallConvGo`) in memory as a single pointer-storage word (`*runtime.funcval`, size `WordSize`, align `WordSize`, `HasPointers=true`, matching official Go `unsafe.Sizeof(func())`, `struct { F func(); B byte }`, and `func → any → func` / `reflect` ABI; calls may still split code and closure env in SSA).
   - Carries `//llgointernal:tls` / `//llgointernal:gls` via `goir.Global.Storage`.
3. **Centralized Compiling-Runtime Policy (`pkg.Policy()`)**:
   - `pkg.Policy().SuppressLoopPreempt()`: disables loop back-edge preemption checks inside `runtime`, `internal/runtime/maps`, and `internal/runtime/atomic` (matching Go's `-+` rule so internal spinlocks & SwissMap probe loops never yield mid-critical-section or infect stdlib into coroutines).
   - `pkg.Policy().SkipCrossPkgInline()` & `pkg.Policy().SeedAllFuncsInReach()` for `runtime`.
4. **Base `Mem2Reg` + Constant Folding / Simple DCE**: Produces clean canonical SSA without cross-package assumptions.
5. **Emit Frozen `L2 RawSummary`**: Per-function local call edges, raw local suspend/safepoint flags, small-function candidate IR bodies, local escape summaries, factory-return concrete types, and concrete interface conversions.

---

## 4. Stage 3: Pure-Metadata Whole-Program IPA (`internal/ipa`)

Runs a fast fixed-point over `[]*goir.RawSummary` **without mutating any IR** ([internal/ipa/ipa.go](../../internal/ipa/ipa.go)):
- Stage 2 records package imports, assembly roots, data/method-table references, ordered initializer definitions/uses and effects, and local reflection and runtime capabilities. `goir.RawSummary.Digest()` is stored in the L2 index. Missing reachability metadata conservatively retains initialization and method tables.
- `ipa.ProgramFacts.PkgFacts(path)` reports package and initializer reachability, purity, pruned statement indices, the ordered foreign initializer calls emitted by this package, and the effective keep-all-safe-stdlib (`KeepAllSafeStd` / `IsSharedStdPkg(path)`) decision. Initializer indices refer to that package's canonical statement order. **Unified Shared-Stdlib De-Specialization Contract**: when `IsSharedStdPkg(path)` is `true`, Stage 4–6 codegen and `ComputeSliceHash` consume the **exact same entry-independent conservative query set** — `IfaceSlotForPkg(path, slot)` returns empty (no entry-specific monomorphic/bimorphic devirtualization or closed-world interface escape specialization), `FactoryMethodForPkg(path, call, slot)` returns `("", false)`, `NeedsAllMethodTablesForPkg(path)` returns `true`, and interface calls inside that package conservatively set `MaySuspend = true, MaySafepoint = true` (propagated transitively backward across direct callers in $O(V + E)$ time). A shared package reuses one compiled L3 `.o` across entries whenever **all consumed direct-callee call facts and other codegen inputs (such as `HasCCallback` and build configuration) match** (the standard case when the full safe-stdlib dependency closure is listed in `KeepAllSafeStd` and whole-program codegen flags match); if a shared package directly calls a non-shared package whose resolved `FuncFacts` change across entries, or a whole-program flag such as `HasCCallback` changes, `ComputeSliceHash` invalidates that shared package automatically to keep calling conventions and GC safepoints sound, while user packages still receive full closed-world specialization (verified by [formal_cache_test.go](../../internal/ipa/formal_cache_test.go) and [formal_model_test.go](../../internal/dag/formal_model_test.go)).
- `ProgramCaps().NeedsAllMethodTables()` covers reflection and dynamic interface assertions. Lower passes `!facts.NeedsAllMethodTablesForPkg(pkgPath)` to `reflectdata.Options.PruneMethodTables` and package-local skip/statement decisions to `staticdata.Options`. Ordinary non-shared package slices record the resulting method-table decision. The CGU that emits entry startup consumes `ProgramCaps().RuntimeInitFlags` for allocator, concurrency, argument and panic setup and keys that choice through `dag.StartupConfig`. The full fixed point derives these flags from reachable functions and initializers.
- **Reachability**: Dead-code pruning starting from `main.main`, `init`, `//export`, `//go:wasmexport`, `C.`/`stdcall.` exported bodies, and `SeedAllFuncsInReach` runtime hooks.
- **Exact `MaySuspend` & `MaySafepoint` / `IsPureLeaf` Closures**: Proves minimal suspending set for zero-overhead non-suspending fast paths and pure-leaf functions needing zero GC shadow frames and eligible for `FlagNoUnwind`. Any function containing an unresolved indirect call through a function value (`FuncSummary.HasIndirectCall == true`, e.g., `func run(f func()) { f() }`) conservatively propagates `MaySafepoint = true` and `MaySuspend = true` (disqualifying `IsPureLeaf`), and any function that may panic locally (`FuncSummary.UsesPanic == true` via `goir.IsLocalPanicValue`, including unchecked bounds/nil checks, variable integer division/remainder, signed shifts, or slice-to-array conversions) is likewise excluded from `IsPureLeaf` (both in Stage 3 `ipa` and Stage 4 `$spec.*` derived facts) so callers never attach `FlagNoUnwind` across a panicking leaf.
- **Closed-World RTA Concrete Types & Modular Factory-Return Map**: Populates `IfaceSlotFacts` (1-target monomorphic and 2-target bimorphic guarded WPD) plus `FactoryMethod` (e.g., `crypto/sha256.New() -> *Digest`).
- **Escape Summaries & Closed-World Interface Meet**: Publishes each reachable function's normalized Stage 2 `goir.LocalEscape` summary (`ParamEscapes`, `ParamReadOnly` via `ReadOnlyParamMask` for cross-package zero-copy `[]byte(s)`, `ParamAliasesReturn`, `HasExactReturnSlots`, & per-return-slot `ParamAliasesReturnSlot` via `RetSlotParamMasks` with conservative fallback to `true` for all non-negative return slots when only coarse `RetAliasParamMask` is available, `EnvFieldEscapes`) and computes the sound closed-world lattice meet (`meetEscape`) across all live concrete implementations of each interface method slot (falling back to conservative `Known()==false` for missing/unreachable functions, open-world slots, and shared-stdlib slots; Stage 4 `internal/escape` applies these summaries against SSA call arguments) — all hashed into `RawSummary.Digest()` and callers' `ComputeSliceHash`.
- **Exact Assumption-Closure Cache Digest (`facts.ComputeSliceHash(pkgSummary, buildConfigSalt)`)**:
  - Stage 1 (`L1 ExportData`) and Stage 2 (`Canonical goir.Package` + `L2 RawSummary`) are **program-independent** and 100% shared across all binaries/tests.
  - Stage 4–7 outputs (`.o`/`.bc`) depend on closed-world facts and are keyed by **`ProgramFacts.SliceHash(pkgPath)`**, which hashes **every whole-program assumption consumed when compiling `pkgPath`**:
    1. Each own function's resolved `FuncFacts` (`Reachable`, `MaySuspend`, `MaySafepoint`, `IsPureLeaf`, `Escape`);
    2. Every direct callee's `FuncFacts`, `InlineBodyHash` (when `InlineCandidate == true`), and matched `FactoryMethod` edges (keyed by typed `FactoryKey` and resolved through pre-built bidirectional call/slot adjacency indexes using adaptive smaller-side intersection bounded by $O(\sum_{c \in C} \min(\deg(c), |S|) + \sum_{s \in S} \min(\deg(s), |C|))$, avoiding both $|C| \times |S|$ scans on sparse maps and full global fan-in scans on popular slots), **closed transitively across all cross-package inline candidates** (so `p.Run -> inlined q.Wrap -> r.Step` hashes `q.Wrap`'s body digest AND `r.Step`'s `MaySuspend`/`MaySafepoint`/`Escape` facts and interface slots);
    3. Every `IfaceSlotFacts` (monomorphic/bimorphic target names, escape summary, AND the full `FuncFacts` of every resolved monomorphic/bimorphic target — also transitively expanded if inlineable) across all direct and inline-introduced `IfaceCallSlots`;
    4. Package-level `PkgFacts` (reachability, init pruning/order, `KeepAllSafeStd`), `ProgramCaps().NeedsAllMethodTables()`, `HasCCallback`, and `buildConfigSalt` (`Target`, `OptLevel`, `CoroMode`, `GCModeCaps`, etc.). `ProgramCaps().RuntimeInitFlags` is excluded from ordinary dependency `SliceHash` and applied only to the entry startup CGU via `dag.StartupConfig`.
  - **Cross-Test-Binary Soundness (`a.test` vs. `b.test` sharing `p`)**: Verified by [internal/ipa/ipa_test.go](../../internal/ipa/ipa_test.go) — if `a.test` and `a2.test` agree on all assumptions consumed by `p`, `SliceHash("p")` matches and L3 `.o` is safely reused; if `b.test` introduces a second implementation `B` for `p`'s interface slot (invalidating monomorphic devirt to `A.M`), `SliceHash("p")` changes automatically so `b.test` shares L1/L2 canonical GoIR while compiling a distinct Stage 4–7 `.o`.

---

## 5. Stage 4: Single-Pass Forward Optimization (`internal/opt` + `devirtualize` / `inline` / `escape` / `prove`)

Orchestrated by [internal/opt/compile.go](../../internal/opt/compile.go) using a `cmd/compile/internal/ssa/compile.go`-style `Pass` table (`DefaultPasses()`), optional per-pass `-d=checkir` verification, `LLGOSSAFUNC=<sym>` textual/HTML phase dumps, `-m` diagnostics, and reusable per-worker `ssa.Cache` scratch buffers. Consumes frozen `*goir.Package` + frozen `*ipa.ProgramFacts` (package-parallel) and executes in **strict forward order — every pass runs once, never revisited**:

1. **`Intrinsics` Recognition**: Rewrites `math/bits` (`OnesCount`, `LeadingZeros`, `TrailingZeros`, `RotateLeft`, `ReverseBytes`, `Add`/`Sub`/`Mul`), `math` (`Sqrt`, `FMA`, `Abs`, `Floor`, `Ceil`, `Trunc`), and `internal/bytealg` into canonical hardware `goir.OpIntrinsic` ops.
2. **`internal/devirtualize` (RTA + Factory + Guarded WPD Lowering)**:
   - Consumes `facts.IfaceSlotForPkg(pkgPath, k)` and `facts.FactoryMethodForPkg(pkgPath, call, k)` (automatically opting out on `IsSharedStdPkg(pkgPath)` packages).
   - Rewrites closed-world monomorphic and factory targets into static `OpCall` with a nil-interface guard (`OpIfaceType` + `OpNilCheck`, elided when the receiver is provably non-nil from concrete `OpMakeIface`) and receiver unboxing (`OpIfaceData<*T>` + `OpLoad<T>` for non-pointer value receivers in both monomorphic and bimorphic fast paths).
   - For non-LTO builds, lowers guarded 1-2 target devirtualization directly into explicit control flow (`if dynType == @targetType { unbox; call @target } else { indirect }` with branch weights) so Stage 7 backends need **no duplicate CGU-level WPD target table**; Phase 2 ThinLTO WPD (if additionally enabled) uses call-site metadata only on remaining indirect calls.
   - Supports **higher-order static-callback specialization (`MaySuspendWithStaticParams`)** for helpers such as `sort.Slice`, `slices.SortFunc`, and iterators when bound to proven non-suspending callbacks, publishing synthesized `$spec.*` facts onto `pkg.SetDerivedFuncFacts` / `opts.SpecFacts` (using shared `goir.IsLocalSafepointValue` for safepoint classification) so downstream Stage 4 `escape` and Stage 5 `coro` do not fall back to conservative unknown-function assumptions.
3. **Unified `internal/opt/inline` (Intra- & Cross-Package, Bounded Thin-Wrapper Rounds) + `devirtualize-post-inline`**: One unified cost-model inliner (`DefaultMaxCost = 80`, matching `cmd/compile/internal/inline`, with up to 3 bounded bottom-up rounds for thin wrappers such as `sha256.New -> internal.New` and `slices.Grow`, guided optionally by Go pprof CPU profiles via `-pgo=auto|off|<path>` / `default.pgo`) operating on the stage-owned working package and reading imported frozen callee bodies on demand from the L2 cache via `inline.BodyReader` (mirroring `cmd/compile`'s `importBodyReader`, while keeping Stage 3 `ipa` metadata-only). Cross-package expansion is gated on `facts.InlineCandidate(sym)` and `goir.FuncBodyHash(callee) == cand.InlineBodyHash` -- where `FuncBodyHash` is a canonical semantic digest covering `FuncPolicy` (including `PolicyNoInline`, `PolicyUintptrEscapes`, and `PolicySkipCrossInl`), `TargetFeatures`, signature, and SSA body independently of `Func.String()` debug formatting (guaranteeing exact consistency with `ProgramFacts.SliceHash`). It refuses `PolicyNoInline` and `PolicyUintptrEscapes` callees (preserving call sites for post-inline `escape` / `KeepAlive` analysis, matching `cmd/compile`), and cleanly skips optional expansion whenever a cross-package callee references unexported/unavailable foreign types. Immediately after inlining, a lightweight `devirtualize-post-inline` (`IfaceOnly: true`) pass resolves concrete `OpMakeIface` receivers exposed across inlined factory wrappers before `escape` runs.
4. **Single `internal/escape` Analysis**: Runs once with complete post-inline, post-devirt, interprocedural `FuncFacts.Escape()` + `IfaceSlotFacts.Escape()` visibility, consulting the Stage 4 `SpecFacts`/`DerivedFuncFacts` overlay for synthesized `$spec.*` clones (honoring `internal/abi.NoEscape` and `#cgo noescape`, emitting Go-compatible `-m`/`-m=2` diagnostics):
   - Enforces **cross-suspend native-stack safety** (`internal/escape/suspend.go`, formally proved in `verify/lean/Escape.lean`): when `lookupFuncFacts` reports `MaySuspend()` is true, allocations whose derived addresses survive across a suspending site (or reside in a suspending loop) stay/promote directly to `OpHeapAlloc` (preserving `FlagNoScan`), avoiding wasteful Stage 4 stack-promotion followed by Stage 5 re-promotion while keeping dead-before-suspend and strictly post-suspend locals on the native OS stack;
   - Promotes non-escaping heap allocations and `MakeSlice` backing arrays to stack allocas with strict safety caps (**64 KiB** max single object/slice, **128 KiB** cumulative per-function budget — matching Go's `MaxImplicitStackVarSize` and protecting 512 KiB worker stacks);
   - Routes non-escaping large buffers (`io.Copy` 32 KiB) to **Per-G LIFO Data Side-Stack (`dstack`)**;
   - Routes small non-escaping maps to **stack-allocated SwissMap**;
   - Tags `FlagNoScan` and computes exact `NoCapture` parameter masks (`ParamAttr`).
5. **Single `internal/opt/prove` (Poset-Based BCE + `NilCheck` Elimination)**: Uses `fn.DomTree()` and `fn.Loops()` induction variables (mirroring `cmd/compile/internal/ssa/prove.go` and `poset.go`) to prove bounds/subslice checks and non-nil invariants across post-inline code (including tagging provably non-nil `OpLoad`, `OpStore`, `OpIfaceCall`, and `OpCallIndirect` with `FlagNonNil`).
6. **`CombineBytes` + `ClosureOpt` + `CWrapCoalesce` + Zero-Sized Interface Elision**:
   - `CombineBytes`: merges byte loads/stores into wide loads + bswap;
   - `ClosureOpt`: eliminates non-escaping closure allocations, elides zero-sized interface boxing, and **hoists provably read-only closure `.env` field loads out of loops to block 0**;
   - `CWrapCoalesce`: merges consecutive blocking `ForeignCall` ops in the same basic block (separated only by pure/non-allocating/non-suspending ops) into a single outer `inCSince` enter/exit region (`FlagNoExitC` / `FlagNoEnterC`).
7. **Single `Loop Strip-Mining` (`loopresched`)**: Hoists `PreemptCheck` out of tight countable loops (marking proven pure-leaf inner loops safepoint-free); because inlining is already complete, Strip-Mining never needs incremental re-execution later.
8. **`FMV` (Function Multi-Versioning, Phase 2)**: Scans CPU-feature-guarded SIMD branches (`if archsimd.X86.AVX2() { ... }`) and outlines each guarded subgraph into a sibling `NoInline` function tagged with `TargetFeatures("+avx2" / "+avx512")`.

*(Stage 5 — `internal/coro` — runs next; see [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md).)*

---

## 6. Stage 6: Monotonic Lowering (`internal/lower` + `reflectdata` / `staticdata` / `liveness` / `dwarfgen`) → Layer 2 `internal/lir`

Transforms `Coro goir` into frozen `*lir.CGU` ([internal/lir/cgu.go](../../internal/lir/cgu.go)) via strictly ordered, non-overlapping sub-steps orchestrated by [internal/lower/lower.go](../../internal/lower/lower.go):

- **6.1 Go Data, `internal/reflectdata`, `internal/staticdata`, Large-Aggregate Lowering, GLS & Interop Lowering**: Target- & Go-version-accurate RTTI (`reflectdata`: Go 1.24–1.27+ descriptors, **compiler-synthesized per-struct `Eq`/`Hash`**, interface itables/vtables), `staticdata` (globals, `//go:embed`, `pkginit`, and package-local `-ldflags -X` string global overrides via `staticdata.Options.StringOverrides` so L2 stays shared; Phase 0 CLI/driver wiring pending), **by-address large-aggregate lowering** (aggregates above `lower.MaxScalarAggregateBytes = 64` — e.g. large structs/arrays such as `[4096]uint64` — MUST lower via `OpGEP`/`OpFieldPtr` + `OpMemcpy`/`OpMemmove`/`OpMemset` + `sret`/`byval` rather than oversized by-value SSA aggregates in signatures, loads/stores, phis, selects, or calls; enforced via production `(*lir.CGU).VerifyAggregateLimit(lower.MaxScalarAggregateBytes)` in Phase 0 `lower.Run` and exercised by [agg_shape_formal_test.go](../../internal/lower/agg_shape_formal_test.go)), **type-specialized SwissMap fast paths** (`fast32`/`fast64`/`faststr`/`fastptr` + `<=128B` direct access), `slice`/`string`/`iface`/`closure` (`*funcval` + `swiftself`), `chan`/`select`, `//llgointernal:gls` per-goroutine slot lowering, uniform `atomic` ops, and `nosuspend` guard sinking.
- **6.2 C & C++ Interop Lowering**: Physical `cabi` classification (`aapcs64`, `sysv_x64`, `win64`, `abi32`) into `sret`/`byval`/register-split signatures; `//llgointernal:tls` lowering to `lir.Global.TLSModel`; per-site epoch-token `CFence` split for blocking `ForeignCall`s (excluding `IsNoCFenceC`, `IsAllowlistedNonBlockingC`, `#cgo nocallback`); C/C++→Go `$ccb` boundary wrappers. Every `invoke` inside a fast-path `in_c_since = 1` region MUST unwind through a dedicated exit-C landingpad that clears `in_c_since` and reacquires `P` if `sysmon` detached `M` **before** entering Go `defer`/catch code (so cooperative STW never mistakes an unwinding Go thread for a parked C call).
- **6.3 Defer & Exception Lowering**: Open-Coded Defer bitmasks + acyclic DWARF `invoke`/`landingpad` (or SJLJ / Windows SEH on non-DWARF targets).
- **6.4 `GCModeCaps`-Driven Precise GC Lowering (`internal/liveness`, Single Pass)**:
  - Consults active `profile.Caps()` (skips shadow roots and/or write barriers for `bdwgc`, `nogc`, `arena`).
  - Inserts hybrid Yuasa+Dijkstra write barriers reusing dominating `tlsPtr` (`wb_ptr_tls` / `tlsPtr + offset` for `gc_mcache`/`cur_m`).
  - Runs [internal/liveness/liveness.go](../../internal/liveness/liveness.go) strictly on Layer-2 `lir` (backed by `internal/ssa` and `internal/bitvec`, zero `goir` import): `lower` supplies `RootInput{GCRoots, BaseOf, Safepoints, KeepAlives}` (distinguishing Go heap `PhysPtr`s from raw C `PhysPtr`s, collapsing interior-pointer / `GEP` / single-base `PHI`/`Select` aliases onto one base root, and anchoring `KeepAlive`/`uintptrescapes` lifetimes exclusively on non-`OpPhi` concrete instructions; `OpPhi` anchors in `Safepoints`/`KeepAlives` are explicitly rejected at entry), and `Analyze` returns `Plan{ShadowSlots, ValueSlot, Maps[sp]{LivePtrs, Bindings}}` specifying both the compact GC bitmap and the exact `(Slot, Value)` bindings to spill at every safepoint while reusing slots for non-overlapping roots and shrink-wrapping `gcPush`/`gcPop` off non-safepoint fast paths.
- **6.5 `internal/dwarfgen`, `lower` Cleanup Invariants & `cgu.VerifyAndFreeze()` Structural Gate**: Emits DWARF debug metadata via [internal/dwarfgen/dwarfgen.go](../../internal/dwarfgen/dwarfgen.go) and returns one verified, frozen package-level `*lir.CGU` (constructed by single-owner `lower`, validated and sealed via `VerifyAndFreeze()` before handoff; codegen lazily plans large package CGUs with `lir.PlanShards` and materializes only L3-miss shards via `lir.MaterializeShard`). Responsibilities are cleanly separated so generic `internal/lir` never hardcodes Go runtime symbol protocols:
  - **`internal/lower` (Phase 0 Positive/Negative Acceptance Gate)**: Owns emitting **balanced GC shadow-stack frames (`gcPush`/`gcPop`) along every function exit path** (both normal `ret` and every exceptional `landingpad` → `ret`/`resume` exit) and **balanced C-exit transitions** (clearing `in_c_since` and reacquiring `P` if detached) on unwind edges leaving active C-call regions.
  - **`lir.CGU.Verify()` (Enforced Today)**: Generic physical LIR structural gate asserting valid physical type table (exact fixed storage widths per scalar `PhysKind` with target-specific alignment rules, `PhysPtr` width matching `CGU.AddrSize`, positive scalar-element `PhysVec` lanes with valid SIMD vector construction verified when `simd/archsimd` lands, array multiplication overflow, and struct layout size bounds), valid global/func/value `TypeID`s, full-width relocation bounds within each global object, valid `FuncSpec`, valid `BlockKind` arity/controls, landingpad incoming-edge purity (every predecessor of an `OpLandingPad` block MUST be a `BlockInvoke` unwind edge), LLVM `BlockInvoke` normal-edge value dominance (invoke return values are defined ONLY along the normal edge, never on unwind paths), and `ssa.VerifySSA`.

### 6.6 Single Source of Truth for Compiler Contracts *(In-Flight `#3505`)*

To eliminate drift across GoIR summary construction, optimization, lowering, and backend code emission, shared contract tables live in single authoritative packages:

- **C-Call Safety & DWARF EH Policy**: [directive/safety.go](../../directive/safety.go) is the sole source of truth for `IsAllowlistedNonBlockingC` and `IsNoCFenceC`, and `(*target.Spec).UsesDwarfEH()` is the sole DWARF EH target predicate. Duplicated local tables in `internal/lower/cgo_policy.go` are removed so `_setjmpex`, `__vfork`, `__siglongjmp`, `llgo_setjmp`, `savectx`, and allowlisted libc helpers stay uniform across all lowering paths.
- **Unified `internal/rtcontract` Symbol & Intrinsic Catalog**: [internal/rtcontract/rtcontract.go](../../internal/rtcontract/rtcontract.go) (`SymAttr` bitmasks) and `internal/rtcontract/intrinsics.go` centralize runtime symbol contracts and 140 target-aware hardware intrinsics (including all 58 `sync/atomic.*` and `internal/runtime/atomic.*` hardware atomics plus `runtime.linuxSigreturnPtr`):
  - **1:1 AST Parity Gate**: `TestHardwareIntrinsicParityWithRTContract` (`internal/lower/target/intrinsics_parity_test.go`) mechanically checks 1:1 AST parity between `internal/rtcontract` and [internal/lower/target/intrinsics.go](../../internal/lower/target/intrinsics.go);
  - **WordSize-Gated 64-Bit Atomics**: 64-bit stdlib atomic intrinsics require `WordSize == 8` so 32-bit targets preserve out-of-line alignment panic checks;
  - **Accurate `IsNoPanicDecl`**: `internal/goir/build_summary.go` queries `rtcontract.IsNoPanicDecl(sym, wordSize)` (and `rtcontract.NoPanicRuntimeSyms()` unifies `goir.NonPanicRuntimeSyms()` and `lower.NoUnwindRuntimeCalls()`), preventing false `MayPanic` marking on bodyless `sync/atomic.*`, `runtime.print*`, and read-only assembly declarations (`memequal*`, `internal/bytealg.*`, `internal/runtime/maps.memHash*`);
  - **ABI Offset Hygiene**: Lowering hooks (`internal/lower/gcshadow/inline_hooks.go`) read `gc.CoroFrameABI.StateOffset` and `gc.TLSLayout.SuspFrameOffset` directly instead of hardcoded word multiples.

### 6.7 Hot-Path Codegen Ceiling Design *(In-Flight `#3508` & Planned Follow-Ups)*

- **Cold TLS Sinking & Darwin Mach-O Anti-Hoist Helper (`#3508`)**:
  - In [internal/lower/gcshadow/lpad.go](../../internal/lower/gcshadow/lpad.go), `selectSharedTLSBlock` stops merging a cold shadow-stack region's `pushBlock` with disjoint `existingTLSBlocks` via `domLCA` (which previously collapsed onto entry block `b0` and hoisted `runtime.tlsPtr()` onto TLS-free fast paths). TLS handles are shared only when one block already dominates the other.
  - On Darwin Mach-O, `@llvm.threadlocal.address` lowers to an indirect `_tlv_get_addr` call yet carries LLVM `speculatable` + `memory(none)`, allowing LICM and SimplifyCFG to hoist it out of cold branches into fast-path entries and loop preheaders. Non-entry user-package TLS accesses and cold `available_externally` `runtime.tlsPtr` calls therefore route through a module-internal `noinline nounwind memory(none)` `preserve_mostcc` helper (`__llgo.tls.cold.<sym>`) anchored by an empty `asm "", "=r,0"` — preserving GVN/EarlyCSE deduplication while blocking speculative hoisting, and keeping entry-block and `package runtime` hot-path TLS inline.
- **Runtime Subsystem-Affinity Sharding (`#3508`)**: `internal/lir/shard_affinity.go` deterministically groups `package runtime` functions across 5 hot subsystem buckets (channels/select/`rtMutex`/sema; scheduler/runq/coro; GC/alloc/mcache/mark/sweep; netpoll/timers/sysmon; maps/slices/strings/hashing) while distributing remaining symbols across remaining shards. This preserves L3 deterministic content hashes while allowing LLVM `-O2` to inline intra-subsystem hot helpers (`(*rtMutex).lock`/`unlock`, `chansendFinish`/`chanrecvFinish`, `(*waitq).dequeue`, `claimSudog`/`completeSudog`).
- **Branch Probability Hints (`#3508`)**: Coroutine lowering tags `isSusp` (`tls.suspFrame != nil`) checks with `goir.FlagUnlikely` in both initial and `$resume` functions, and the LLVM backend lowers `lir.FlagLikely` / `lir.FlagUnlikely` on `BlockIf` controls to `@llvm.expect.i1(..., true/false)` across coroutine suspend checks, write-barrier guards, and CGo/CFence guards.
- **Channel Zeroing & Multi-Pointer Write Barrier Trimming (`#3508`)**: [internal/lower/lower_chan.go](../../internal/lower/lower_chan.go) omits the redundant pre-call `OpMemset` in `lowerChanRecv` whenever `gcshadow` already zeroes the slot (or when neither shadow roots nor write barriers are enabled); [internal/lower/lower_wb.go](../../internal/lower/lower_wb.go) folds pre-Yuasa and post-Dijkstra `runtime.gcWriteBarrierRange` calls on multi-pointer and large pointer-bearing aggregate heap stores under a single `FlagUnlikely` GC-marking guard in non-cold functions so the uncontended fast path executes one check and zero calls.
- **Planned Follow-Up Roadmap**: Exclude cold `OpPanic` paths from inline cost budgets so panic-guarded fast paths remain inlineable, and enable selective cross-package inlining for small `runtime` hot leaf hooks (such as `sync.Pool.pin` / `procPin`).

### 6.8 Frontend Single-Parse AST Reuse *(In-Flight `#3509`)*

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

Under the 2-symbol ABI, callees preserve their exact Go signatures and signal suspension strictly through `tls.suspFrame`. To avoid repeated `_tlv_get_addr` calls on Darwin or emulated-TLS targets, Stage 6 hoists **at most one dominating `@runtime.tlsPtr()`** per function (or loop preheader / cold branch when only a cold branch contains a safepoint or may-suspend call) and reuses that `%tls` value across every suspend check, write barrier, shadow-stack push/pop, and C-call transition.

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
; runtime.tlsState hot prefix (64-bit, Proposal 03 §2.2): gcFrame @0, suspFrame @8 (transient handoff), m @16, curG @24
; (distinct from persistent g.rootFrame on runtime.g owned by the scheduler)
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

# Multi-Module Layout, Middle-End SSAOpt & Incremental Cache Blueprint (Proposal #3215)

This document records the concrete architecture and delivery plan for separating
LLGo's pure-Go library surface—organized 1:1 after `go/*` and
`golang.org/x/tools/go/*`—from the LLVM/CGo compiler CLI, layering a pure-Go
compiler middle-end (`cmd/compiler/ssaopt`) over `llgo/ssa`, and pairing it with
a compact binary package-summary cache and a target-accurate stdlib `go/types`
patch.

## Target Module Graph (`golang.org/x/tools`-Aligned)

```text
github.com/xgo-dev/llgo              (root go.mod — strict Go baseline: go 1.20, zero external deps, zero replace)
├── directive/                       Pure-Go //llgo:*, //go:*, //export, //llgointernal:* parsing & semantics
├── target/                          Pure-Go target triple, arch, and ABI/layout spec model
├── types/                           1:1 go/types + first-class LLGo directives, CallConv, layout, GC, ABI, SIMD [API-guarded]
│   └── typeutil/                    1:1 golang.org/x/tools/go/types/typeutil                                    [API-guarded]
├── ssa/                             1:1 golang.org/x/tools/go/ssa + source-level facts (CallKind, Intrinsic, RecvNilCheck) [API-guarded]
│   └── ssautil/                     1:1 golang.org/x/tools/go/ssa/ssautil
├── callgraph/                       1:1 golang.org/x/tools/go/callgraph                                         [API-guarded]
│   └── rta/                         1:1 golang.org/x/tools/go/callgraph/rta                                     [API-guarded]
├── exportdata/                      1:1 golang.org/x/tools/go/gcexportdata (format v4 with LLGo metadata)       [API-guarded]
└── runtime/go.mod                   (separate module, go 1.20)

github.com/xgo-dev/llgo/cmd          (cmd/go.mod — latest Go toolchain, go 1.27.0)
├── llgo/                            CLI entrypoint (`llgo`, package main)
├── xtool/                           LLVM/C toolchain bindings (package main tools)
├── chore/                           Repository maintenance utilities (package main tools)
├── internal/                        `llgo` CLI subcommands & flag handling (aligned with Go's cmd/go/internal/*)
└── compiler/                        Compiler implementation packages
    ├── build/                       Compilation driver, cache orchestration, linking & packaging
    ├── frontcache/                  Type graph and function identity for frontend cache summaries
    ├── pkgmeta/                     Compact binary per-package summaries (`.llgoex`: escape, inline, call edges)
    ├── goescape/                    Pure-Go escape analysis (decoupled from LLVM)
    ├── ssaopt/                      Pure-Go, zero-LLVM Go-semantic middle-end (`FunctionPlan`, passes & plan verifier)
    ├── cl/                          Go SSA → LLVM IR frontend translator (relocated from `cmd/cl`)
    ├── llvmgen/                     LLVM IR code generator, ABI/GC/DWARF/SIMD lowering
    └── ...                          (packages, typepatch, plan9asm, cabi, crosscompile, env, locality, dcepass, ...)

go.work                              Coordinates `.`, `./cmd`, `./runtime`, `./test`, `./dev`, `./benchmark`
```

### Package Taxonomy Mapping (`go/*` & `golang.org/x/tools/go/*` ↔ `llgo/*`)

| Upstream counterpart | `github.com/xgo-dev/llgo` package | Role |
|---|---|---|
| `go/types` | `llgo/types` | 1:1 non-deprecated `go/types` parity + first-class LLGo metadata (`Package`/`Func`/`Var` directives, `CallConv`, `Locality`, `WasmImport`/`WasmExport`, `NoInline`/`NoInterface`/`NoEscape`/`UintptrEscapes`/`NoSplit`, `HasClosureEnv`, `Skip*`) & canonical `Context` layout/ABI/SIMD (`types/api_guard_test.go`) |
| `x/tools/go/types/typeutil` | `llgo/types/typeutil` | 1:1 `Hasher`, `Map`, `MethodSetCache`, `Callee`, `StaticCallee`, `Dependencies`, `IntuitiveMethodSet` |
| `x/tools/go/ssa` + `ssautil` | `llgo/ssa`, `llgo/ssa/ssautil` | 1:1 `Program`, `Package`, `Function`, `BasicBlock`, `Value`, `Instruction`, all 37 instructions + source-level LLGo facts (`CallKind`, `Intrinsic`, `RecvNilCheck`); backend codegen policies (`NoScan`, `StaticBytes`) belong in `cmd/compiler/ssaopt` (`cmd/compiler/cl/xtools_parity_guard_test.go`) |
| `x/tools/go/callgraph` + `callgraph/rta` | `llgo/callgraph`, `llgo/callgraph/rta` | 1:1 `Graph`/`Node`/`Edge`/helpers and Rapid Type Analysis (`rta.Analyze`/`Result`) |
| `x/tools/go/gcexportdata` | `llgo/exportdata` | 1:1 `Read`, `Write`, `ReadBundle`, `WriteBundle`, `NewImporter` (`types.ImporterFrom`); format v4 round-trips all LLGo `Package`/`Func`/`Method`/`Var` metadata |
| *(LLGo-specific)* | `llgo/directive`, `llgo/target` | Directive parsing & target/ABI spec model |

## Single Canonical Type Context & Direct Lowering Contract (M0)

Downstream compiler stages consume `llgo/types` and `llgo/ssa` directly without
recomputing target sizes or cloning/patching semantic type graphs:

1. **Single shared `*llgo/types.Context` (`Sizes` source of truth)**:
   `llvmgen.NewProgram(target)` builds one target-configured `*types.Context`
   (`prog.TypeContext()`), which is shared across `packages.Deduper`,
   `types.Config.Context`/`Sizes`, `cmd/compiler/goescape`, `cmd/compiler/ssaopt`,
   `cmd/compiler/cl`, `cmd/compiler/llvmgen` (including DWARF `di.go`), and
   `cmd/compiler/llvmgen/abi`. Ad-hoc `StdSizes` / `effectiveTypeSizes` overrides
   are eliminated.
2. **Zero semantic type cloning (`Expr.Type.RawType()` is always clean `llgo/types.Type`)**:
   `cmd/compiler/llvmgen` no longer clones the `types.Type` graph (`gocvt`) or
   synthesizes fake `struct { $f; $data }` types for Go closures. Go
   `*types.Signature` (`CallConv == types.Go`) lowers directly to `vkClosure`
   (`{ ptr, ptr }` or named LLVM struct for named function types), while native
   `//llgo:cdecl`/`//llgo:stdcall` signatures lower to `vkFuncPtr` (`ptr`).
   Runtime `*abi.Type` descriptors remain 100% binary compatible with
   `runtime/abi` and `reflect` (`_llgo_closure$...`, `TFlagClosure`,
   `Kind=Struct`, `$f`/`$data` fields).
3. **Root-module guardrail — Source facts vs. backend decisions**:
   - **Keep source semantics and analysis view stable in root `llgo/types` & `llgo/ssa`**;
     code generation and optimization policies belong to the compiler (`cmd/compiler/ssaopt`).
   - `RecvNilCheck` (implicit pointer dereference on receiver) and type pointer
     presence (`types.Context.Layout` / `HasPointers`) are source/type facts.
   - Allocation scan policy (`AllocAtomicU` / `NoScan`), stack vs. heap vs.
     interface-box placement and check elimination are compiler decisions in
     `cmd/compiler/ssaopt`. Static byte-array initializer folding still runs in
     the SSA builder and consumes `Package.RetainInit` for patched globals.
     Moving it must preserve source API behavior and initializer evaluation.

## Compiler Middle-End Layering (`llgo/ssa` + `cmd/compiler/ssaopt`)

Rather than duplicating LLVM's generic machine/scalar optimization pipeline or
forking the public `llgo/ssa` API away from `x/tools/go/ssa`, LLGo keeps
`llgo/ssa` as the stable source-level SSA and introduces a **pure-Go, zero-LLVM**
compiler middle-end at `cmd/compiler/ssaopt` (mirroring the upper Go-semantic
half of Go's `cmd/compile/internal/ir` + generic SSA operations):

1. **Go-semantic operation granularity preserved before LLVM IR**:

   | Operation | Information retained before LLVM lowering |
   |---|---|
   | **Interface conversion** | Distinguish concrete boxing (`MakeInterface`), interface-to-interface (`ChangeInterface`), and type assertions (`TypeAssert`); preserve dynamic type and nil-interface vs. typed-nil distinction; boxing placement decided by escape + `FunctionPlan`. |
   | **Nil check** | Explicitly distinguish pointer deref, implicit receiver deref (`RecvNilCheck`), and nil interface; preserve defined panic evaluation order even at `-O0`; elimination requires a dominating proof. |
   | **Memory allocation** | Retain Go type, zero-init, and GC scan requirements (via `types.Context`); stack vs. heap vs. `NoScan` (`AllocAtomicU`) vs. box elimination are explicit plan decisions. |
   | **Interface call (`Invoke`)** | Retain interface receiver, method identity, and Go signature so devirtualization runs before indirect function pointer lowering while preserving any required nil check. |
   | **Indexing** | Distinguish array, slice, string, and map; evaluate bounds checks on the original index width before element address computation (e.g., `uint64` indices on Wasm32 checked prior to pointer-width truncation). |

2. **`FunctionPlan` first, optional private MIR only when justified**:
   - **V1 (`M2`)** produces a read-only `ssaopt.FunctionPlan` per `*ssa.Function`,
     consuming pure-Go layout facts (`*types.Context`) and escape analysis
     (`goescape`, decoupled from LLVM backend programs) and emitting explicit
     decisions (nil-check requirements/elisions, allocation & box placement,
     `NoScan`, bounds check elisions, devirt
     targets) consumed by `cmd/compiler/cl`.
   - **Verification**: CFG/Phi invariants continue to be verified by
     `ssa.VerifyFunction`; `ssaopt.VerifyPlan` adds plan-specific invariants
     (valid instruction anchors, every eliminated check has a dominating proof,
     single-stage ownership of checks, and `-O0` semantic preservation).
   - **When to escalate to a private `cmd/compiler/mir`**: Only if a concrete
     pass (such as GC safepoints / write barriers requiring explicit memory-token
     effects) cannot be cleanly expressed and verified with `ssa + FunctionPlan`,
     or profiling demonstrates that pointer-graph construction/decoding is a
     primary bottleneck. If introduced later, it lowers from `llgo/ssa` without
     rewriting the AST frontend.

### Module Invariants

1. **Root `go.mod` (`github.com/xgo-dev/llgo`)**:
   - Declares `go 1.20` (matching `runtime/go.mod`) for maximum downstream
     library compatibility; any Go 1.22+/1.23+ stdlib hooks (such as
     `go/types.Alias`) are isolated behind `//go:build` files.
   - Contains **zero** `github.com/xgo-dev/llvm`, **zero** `golang.org/x/tools`,
     **zero** CGo dependencies, and **zero** `replace` directives.
   - Verified in CI by:
     ```bash
     GOWORK=off CGO_ENABLED=0 go test ./...
     ! GOWORK=off go list -f '{{join .Deps "\n"}}' ./... | grep -qE 'llvm|x/tools'
     ```
2. **Compiler `cmd/go.mod` (`github.com/xgo-dev/llgo/cmd`)**:
   - Declares the latest Go toolchain version matching `.go-version`.
   - Holds `github.com/xgo-dev/llvm` and `golang.org/x/tools` (`packages` /
     `astutil` only; zero `x/tools/go/ssa` in the compiler), and requires
     `github.com/xgo-dev/llgo` and `github.com/xgo-dev/llgo/runtime`.
   - `cmd/compiler/ssaopt` and `cmd/compiler/goescape` maintain **zero**
     `github.com/xgo-dev/llvm` dependency so middle-end analyses and passes are
     fast, pure-Go unit-testable, and reusable across backends.
3. **Workspace (`go.work`)**:
   - Lists `use ( . ./cmd ./runtime ./test ./dev ./benchmark )`.

## Patched Standard Library `go/types` Contract

When LLGo compiles the Go standard library `go/types` package itself (via
`runtime/_patch/go/types/`, alongside existing `runtime/_patch/go/build` and
`runtime/_patch/go/importer`), `go/types` is patched so that `SizesFor` (for
`"llgo"` / `runtime.Compiler`) and default `Sizes` compute target-accurate
`Sizeof`, `Alignof`, and `Offsetsof` matching LLGo's runtime layout rules:

- 2-word Go function/closure values (`{codePtr, envPtr}` = `2 * wordSize`),
- `structs.HostLayout` field alignment,
- target word/alignment rules (64-bit, 32-bit, Wasm32/64 wide Go storage), and
- Go's trailing zero-sized struct field padding.

This patch strictly models standard Go types and does **not** attempt to expose
LLGo-only extension attributes (`//llgo:cdecl`, `//llgo:stdcall`, `NativePtr`,
`SIMDVec`, etc.). Full LLGo physical/ABI extensions live in
`github.com/xgo-dev/llgo/types`, whose `Context.GoSizes()` serves as the pure-Go
reference implementation.

## Incremental Cache Contract (M1)

### Frontend work on an incremental build

| Stage | Implementation | Work on a one-line edit |
|---|---|---|
| Discover packages | `cmd/compiler/packages.LoadMetadata`, upstream `go/packages` and the selected Go command | Resolve effective files, imports, modules and embeds. The build driver supplies target sizes. It normally requests metadata with `-export=false`. Explicit gc flags can request host export data for diagnostics. |
| Load types | `packages.LoadExWithPreloadedMetadata`, `build/frontend_types.go` | In dependency order, try the .llgotypes record before parsing. Its early key covers selected inputs, overlays, target namespace and recursive import keys. A miss goes through parsing, patching as applicable, and the LLGo type checker. |
| Register SSA | `registerAltSSAPkgs`, `registerSSAPkgs`, `ssa.Program.CreatePackage` | Register declarations in the current program so references resolve to the same package, type and function objects. Registration can succeed without SSA instructions for a dependency. |
| Select bodies and certify hits | `build/frontend_prepare.go`, `build/fingerprint.go` | Build the selected packages. Check archive fingerprints and imported link/type identities before using cached contracts. A required inline body or generic instance can select more source packages. An export-only package that needs source triggers a retry before backend publication. |
| Plan, lower and link | `ssaopt.ProgramPlan`, `cl`, `llvmgen`, `build` | Compute function plans on demand for lowering. Reuse verified archives and link snapshots; changing main still requires generating its code and linking the executable. |

A normal native build loads the application's module and LLGo's runtime module
in their respective working directories. The driver prefetches runtime metadata
while loading the application when parallelism permits. With `-p=1` it loads
the runtime graph on demand. Both graphs use the same per-build type context.
Upstream x/tools supplies package discovery. The production SSA builder is
`github.com/xgo-dev/llgo/ssa`, derived from x/tools. The compiler calls this
builder once for each selected package in the attempt. Cached generic methods
are matched by owner, receiver and instantiated signature. A different spelling
of a type alias in a consumer must not cause a second frontend attempt.

On warm builds of etcdctl v3.6.14 and XGo, batching known standard-library
patch imports with the application query reduced the number of host `go list`
invocations from six to four. These comprise two metadata queries (application
and runtime) and their two `ReleaseTags` probes. Only imports selected by the
current patch source enter the graph. Tests, wildcards and external package
drivers use the ordinary discovery path. An 85-package executable without
an extra patch query used four calls both before and after the change.
Persisting a discovery result across builds would require tracking directory
membership, overlays, embed matches, workspace selection and the toolchain.

The Go tool's `Stale` field describes its own build configuration. LLGo must
also validate patches, C source and header inputs, compiler and target flags,
and the dependency artifacts it will link. A dependency can keep its source
files and still need new work when an importer starts using a generic body.
Runtime and alternate implementations, main, and test variants currently keep
source available. The exact eligibility rules live in `frontend_types.go`.

The public **.llgotypes** file carries declarations and LLGo type metadata.
Private frontend records, **.llgoex** summaries and **.linksnap** describe
functions, escape effects, dependencies and link inputs. The private frontend
record references checked package-level named types by package ID and declaration
name. Local types keep their definitions, and generic instances keep their type
arguments. On import the compiler resolves each reference in the corresponding
package scope and checks its calling convention. Standalone link snapshots
carry full definitions. New snapshots use the binary type graph codec, and the
reader also accepts version 1 snapshots with their original JSON payload.
The current compiler
returns to source for required bodies. Serialized inline bodies and generic
templates remain a separate milestone. `-debug-trace` reports
`skipped_parse` and `skipped_ssa` at certification. `packages` counts logical
packages. `registered_ssa_packages` and `built_ssa_packages` count actual SSA
package objects, including distinct alternate implementations. SSA worker events
identify which packages ran the builder. A `backend+publish` event also occurs
for a reused archive. Its `llvm_module_prepared` and `llvm_codegen_started`
fields distinguish LLVM frontend reconstruction and actual package codegen.
Count these by package ID within a logical build, keeping test variants
distinct and including any retries. Verify the executable from each edit.
Record separate untraced runs for end-to-end timing.

Native preprocessing, generated Go metadata, and experimental Go 1.28 bindings
have separate cache and ABI contracts. See [cgo and LLGoFiles](cgo-and-llgofiles.md).

### Remaining migration and performance work

- **Source SSA and compiler policy.** Receiver dereference proofs, fresh append
  storage, intrinsic escape contracts and safepoint package eligibility are
  shared by planning and lowering. The SSA builder has a per-program cutoff
  for byte initializer folding and honors `Package.RetainInit`. The string
  concatenation planner lives in `ssaopt`. Lowering and GC root assignment
  consult the same plan, including the target stack budget and debug uses.
- **Package discovery and parallelism.** User and runtime modules can have
  different workspaces, replacements, flags and overlays. Within one graph
  load, the driver batches missing patch imports per discovery round, interns
  the returned packages by ID and reuses already parsed patch import lists.
  LLGo uses the configured package parallelism for type checking ready packages,
  reading frontend records, hashing local inputs, building selected SSA bodies
  and isolated lowering. Source content digests are shared across the type
  and archive keys for the invocation. Frontend record keys process the graph
  once, treating a cycle through alternate implementations as one component.
  The record loader reserves one worker for type indexing
  when possible. These bounds apply per build; external Go commands have their
  own scheduling. Cold builds which select the same missing dependency as
  their coordination key share one producer through frontend publication.
  Each reader still validates its graph. Different keys can have overlapping
  dependencies, and source-required packages still need frontend work.
  Cross-build discovery caching also needs invalidation for new
  files in previously scanned directories, embeds and workspace selection.
- **Frontend exports.** A certified archive can need source types while reusing
  all its compiled bodies. The root-scoped hint records the dependency input key
  after observing this on a retry. A changed input expires the hint. Measure
  export decoding, function binding and certification before widening eligibility
  to runtime patches. On-demand serialized bodies would also need target and
  type identity checks and a versioned body format.
- **Whole-program optimization.** The production lazy planner supplies local
  escape and devirtualization facts. Tier-2 devirtualization needs a closed-world
  root set and an RTA result. Enabling it for a warm edit adds graph work. Compare
  runtime and code size against compile time on release builds.
- **Linking.** Separate entry-object generation, PCLN work and the final linker
  in timings. Once most dependency SSA builds are skipped, another frontend hit
  cannot remove these costs. Key any reusable link inputs by the selected
  archive set, target, link flags and metadata mode.

### Measuring the remaining work before and during linking

For an ordinary native executable, test both a no-op rebuild and an edit to
main. Count metadata driver calls, source loads, SSA builds, LLVM package
codegen and archive publication by package ID and effective configuration.
A diamond import should produce one dependency archive. Changing target,
patches, tools, C headers, inline inputs or generic instances may require new
work. For cacheable dependency archives in executable builds and single-root
test builds, each worker locks the target/package/fingerprint and checks the
cache again before LLVM lowering. Another process can use the published
archive and link snapshot. The snapshot resolves types against the program's
registered package IDs, including alternative runtime implementations.
A worker that finds an archive under the lock records `cache_hit_after_lock`
in its trace. If it needs to reconstruct a missing or invalid link snapshot,
`link_snapshot_error` gives the cause. The OS releases ownership if a builder exits.
Workers hold one package lock at a time. A forced rebuild, a main package,
a live-module hook, or a whole-program deadcode override can require fresh
compilation. Independent cold processes can still discover packages, type-check
and construct SSA before the archive is published.

The entry object is generated separately from package archives. Its inputs
include initialization order, ABI and export wrappers, runtime and PCLN
records, target and debugger options. Native in-memory emission keys the
entry object by the emitted module bitcode, target machine settings, LTO mode
and toolchain identity. Hits reuse its object while PCLN finalization still
has access to the module. The native main archive uses a content-addressed
link input path. Forced rebuilds, IR dumps/checks and module hooks preserve
the original emission path.
Caching an unchanged final executable also requires validating ordered linker
inputs, external libraries and SDK resolution, flags and linker identity, and
restoring the selected debug/PCLN artifacts together.

A root's `link` span includes finalization. Within it, each `linker driver`
event times one invocation of the external linker driver, including a second
invocation when required by embedded PCLN pruning. Compare driver times,
entry generation, and time left in finalization separately.

LLGo defaults to LTO off. With `-lto=thin` it can pass an explicit cache
directory to the linker. For example, on macOS with LLVM 22 LLD:

```sh
llgo build -Os -lto=thin -ldflags='-extldflags=-Wl,-cache_path_lto,/tmp/llgo-thin-cache' .
```

This reuses ThinLTO backend objects. The linker still selects symbols, lays
out sections and writes the image. ELF LLD and wasm-ld accept
`--thinlto-cache-dir=<dir>`; COFF lld-link accepts `/lldltocache:<dir>`.
Full LTO requires whole-program optimization. For non-LTO edits, measure
entry reuse and final link work separately from ThinLTO. LLD 22's COFF
`/incremental` preserves an unchanged import library. Microsoft's link.exe
supports a different incremental PE workflow using an .ilk database and stable
outputs, which needs a separate Windows toolchain test.

On macOS arm64 with LLVM 22.1.8, three interleaved single-line edits of an
85-package LLGo executable at `-Os -lto=thin` reduced the sum of external
driver times from a median 8.58 s to 2.61 s with a persistent ThinLTO cache.
Both modes invoked the driver twice for embedded PCLN finalization. Each
result was executed. Timing excluded the host compiler stages above. Two-unit
ELF, COFF and Wasm link tests grew the cache from two to three backend objects
after editing one unit and added none on an unchanged relink. With full LTO,
the same cache options on Mach-O, ELF, COFF and Wasm produced no cached objects.

A separate native non-LTO trial captured all 126 LLD inputs using
`--reproduce`. Editing a printed constant changed the main archive and left
the entry object byte-identical. A subsequent no-op build produced identical
input bytes but a different Mach-O binary. Its debug map contained the random
temporary path of the main archive. Replaying the same LLD inputs with stable
entry and archive paths produced identical binaries twice. After implementing
stable archive paths and entry-object reuse, two ordinary no-op LLGo builds
of the same executable produced identical Mach-O hashes and left the cached
link inputs' mtimes unchanged. Each resulting executable ran successfully.

- [LLVM ThinLTO caching](https://clang.llvm.org/docs/ThinLTO.html#incremental)
- [LLVM 22 COFF linker options](https://github.com/llvm/llvm-project/blob/llvmorg-22.1.8/lld/COFF/Options.td#L215-L217)
- [Microsoft incremental linking](https://learn.microsoft.com/en-us/cpp/build/reference/incremental-link-incrementally?view=msvc-170)

## Staged Delivery & Acceptance Gates (M0 → M3)

| Milestone | Scope | Independent Acceptance Gate |
|---|---|---|
| **M0 (#3220 + #3254)** | Pure-Go Go 1.20 core, native `llgo/ssa` cutover, multi-module split, LLGo extensions internalized (`directive`/`types`/`exportdata` v4/`ssa`), single canonical `prog.TypeContext()`, `gocvt` removal | Root Go 1.20/1.22/1.27 matrix + zero `llvm`/`x/tools` deps; full `cmd/compiler/llvmgen`, `cmd/cl`, `cmd/compiler/build`, and ABI/closure/CGo/Wasm tests green |
| **`cl` Relocation** | Mechanical move `cmd/cl` → `cmd/compiler/cl` (updating imports, test generators, fixture paths, CI, coverage) | Zero semantic diff; `cmd/compiler/cl`, `cmd/chore/*`, and CI workflows green |
| **M1 (Incremental Cache Hit Skip)** | Wire `.llgotypes` (`exportdata` v4) + private summary/on-demand body cache into production `packages`/`build` loading path | Warm 1-line edit verifies both wall-clock reduction **and** actual count of unchanged dependency packages skipping parse, type-check, and SSA build |
| **M2 (`cmd/compiler/ssaopt` v1)** | Decouple `PrepareEscapeAnalysis` from LLVM; add pure-Go `ssaopt` (`FunctionPlan` + `VerifyPlan`); pilot receiver nil-check single-owner pipeline (`RecvNilCheck` → `FunctionPlan` → `cl`); migrate `Alloc.NoScan` & `StaticBytes` codegen policies from root `ssa` into `ssaopt` | Zero `llvm` imports in `ssaopt`/`goescape`; `ssa.VerifyFunction` + `ssaopt.VerifyPlan` green; `-O0` semantics & panic evaluation order verified by execution tests |
| **M3 (Go-Semantic Passes)** | Expand `ssaopt` `FunctionPlan` across interface boxing placement, slice/array/string bounds check elimination (preserving wide-index Wasm32 safety), and interface devirtualization (preserving nil checks) | Golden IR + execution regressions green; evaluate private MIR only if concrete memory-effect passes or profiling justify it |

# Proposal 01: Frontend (Public `directive`/`types`/`packages`), Stdlib `go/ast`+`go/parser`+`go/types`, `#3337` Directives & Direct CGo

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Pipeline Stage**: Stage 1 (Front) & Stage 1.5 (Entry Specialization)  
> **Packages**: `directive/` (public L0), `types/` (public L1), `packages/` (public L2), `internal/parser`, `internal/cgo`, `internal/specialize`

---

## 1. Goals

1. **Zero `go`-subprocess package loading** via public `packages/` with full support for `go.mod`, `go.work`, `replace`, `vendor`, `//go:embed`, build tags, sibling native files, and in-memory file overlays (`xgo`/IDE embedding) — while supporting a non-blocking streaming `LoadGraph` mode for `internal/dag` so ASTs are never retained across all packages simultaneously.
2. **Standard-Library Go Frontend**: Build directly on standard-library `go/ast`, `go/parser`, and `go/types` (automatically inheriting the latest Go language specification from the host Go toolchain while honoring each module's `go` directive via `types.Config.GoVersion` down to Go 1.24+).
3. **Object-oriented, method-first public APIs**: Expose frozen OO domain types (`types.Package`, `types.Type`, `types.Object`, `directive.FileDirectives`, `packages.Graph`, `packages.GraphNode`) so semantic queries live directly on the owning entity (`t.HasHostLayout()`, `t.CallConv()`, `t.Layout()`, `obj.LinkSpec()`, `obj.IsTLS()`, `cgo.IsFlagOnly()`) instead of procedural side-table lookups.
4. **Full `#3337` & Cross-Language Interop Surface**: Supports `//llgo:*` public directives (`cdecl`, `stdcall`, `link`, `nonblocking`) and `llgo.file` / `llgo.line`, runtime/stdlib-patch-only `//llgointernal:*` (`tls`, `gls`, `weak`) and `llgointernal.syscall`, dynamic `llvm.*` intrinsics, and C/C++ bindings (with sibling `.cc`/`.cpp`/`.mm` compilation and zero-overhead `import "C"`) -- remaining 100% compatible with `go build`, `go vet`, and `go list`.

---

## 2. Standard-Library Frontend Architecture (`go/ast + go/parser + go/types`)

LLGo NewGen builds its frontend directly on Go's standard library (`go/ast`, `go/parser`, `go/types`):
- **Zero-Conversion Inter-Tool Exchange**: Standard `*ast.File`, `*gotypes.Package`, `gotypes.Type`, and `gotypes.Object` remain the exchange currency across IDEs, linters, `xgo`, and `llcppg`. Whenever a tool already holds a `gotypes.Type` or `gotypes.Object`, `pkg.Type(gt)` and `pkg.Object(obj)` return **nil-safe, frozen OO query handles** (`HasHostLayout()`, `CallConv()`, `Layout()`, `LinkSpec()`, `IsTLS()`, `IsNonBlocking()`).
- **Zero-LLVM Frontend Guarantee**: `packages.Config` accepts `*toolchain.GoToolchain` (from `toolchain.ResolveGo`) and never probes or downloads LLVM/Clang/SDK binaries — an IDE on a machine without LLVM can load and type-check pure Go packages out of the box.
- **Automatic Go Spec Currency**: Language additions in Go 1.24–1.27+ are inherited directly from the Go standard library while per-module `go 1.2x` semantics are enforced via `types.Config.GoVersion`.
- **Fast Incremental Performance via L1 `ExportData`**: Downstream packages import already-checked upstream packages directly from binary L1 `ExportData` without re-parsing or re-typechecking upstream sources, and `internal/dag` releases `*ast.File` and `*gotypes.Info` immediately after Stage 2 builds `Canonical goir`.

---

## 3. Concrete Go API & AST-Extension Definitions

Parsed syntax trees remain standard `*go/ast.File` values. All Stage 1 types and object-oriented methods are defined directly in compilable Go packages verified by `go build` and `go vet`:

| Package | Source Definition | Key Types & Object-Oriented Methods |
|---|---|---|
| `diag` *(Public L0)* | [diag/diag.go](../../diag/diag.go) | `Severity`, `Span`, `Diagnostic` (`IsError()`, `Error()`), `Bag` (`Add()`, `HasErrors()`, `All()`) |
| `directive` *(Public L0)* | [directive/directive.go](../../directive/directive.go) | Single authoritative scanner for all AST-bound `//go:*` (`linkname`, `wasmexport`, `wasmimport`, `embed`, `noinline`, `noescape`, `nosplit`, `nointerface`, `nowritebarrier`, `nowritebarrierrec`, `yeswritebarrierrec`, `systemstack`, `uintptrescapes`, `uintptrkeepalive`, `cgo_import_dynamic`, `cgo_import_static`, `cgo_ldflag`), `//export`, `//llgo:*`, and `//llgointernal:*` directives: `CallConv` (`IsNative()`), `Prefix`, `PackageScope` (`AllowsInternal()`), `Kind`, `LinkOrigin`, `BuiltinOp` (`Prefix()`, `IsInternalOnly()`), `LLVMIntrinsicSpec`, `Directive` (`Prefix()`, `IsInternalOnly()`, `AllowedIn(scope)`, `IsLink()`, `IsExport()`, `IsDeprecated()`), `CgoFlags` (`IsFlagOnly()`, `IsNoEscape()`, `IsNoCallback()`), frozen deep-isolated `FileDirectives` (`All()`, `ForNode()`, `HasCgo()`, `CgoFlags()`, `Diagnostics()`) |
| `internal/parser` | [internal/parser/parser.go](../../internal/parser/parser.go) | `ParsedFile` (`HasCgo()`, `IsFlagOnlyCgo()`) pairing stdlib `*ast.File` with `*directive.FileDirectives` |
| `types` *(Public L1)* | [types/types.go](../../types/types.go) | `StorageClass`, `LayoutInfo` (`FieldOffset()`), `LinkSpec` (`IsForeign()`, `IsLLVMIntrinsic()`, `IsInternalOnly()`, `IsAllowlistedNonBlocking()`, `IsNoCFence()`), nil-safe OO handles `Type` (`HasHostLayout()`, `CallConv()`, `IsNativeFunc()`, `Layout()`, `Size()`, `Align()`, `FieldOffset()`) & `Object` (`LinkSpec()`, `StorageClass()`, `IsTLS()`, `IsGLS()`, `IsNonBlocking()`, `IsNoEscape()`, `IsNoCallback()`, `IsUintptrEscapes()`, `IsWeak()`, `IsNoInterface()`), `Config.Check(...)` -> frozen `Package` (`GoVersion()`, `ExportData()`, `ExportHash()`, `Sizes()`, `Type()`, `Object()`, `Lookup()`) |
| `packages` *(Public L2)* | [packages/packages.go](../../packages/packages.go), [packages/prune.go](../../packages/prune.go) | `LoadMode`, `Config` (taking `*toolchain.GoToolchain`, zero LLVM), `Config.LoadGraph(...)` → `Graph` (`Node()`, `Prune()`, Go 1.21+ lexical ready-set `TopologicalOrder()`) & `GraphNode` (`SourceOverlay`, `Scope()`, `HasImportC()`, `IsTest()`, `HasNativeSources()`, `HasPlan9Asm()`), plus `Config.Load(...)` → `[]*Package` |

---

## 4. `llgo` vs. `llgointernal` Prefix & Scope Contract

`llgointernal` shares the **exact same directive and linkname mechanism** as `llgo` (`//llgointernal:<directive>` parallels `//llgo:<directive>`, and `llgointernal.<op>` parallels `llgo.<op>`), but enforces two strict separation rules:

1. **Disjoint Instruction Sets**: Directives and builtin operations belong exclusively to **either** the `llgo` prefix **or** the `llgointernal` prefix — never both.
   - **`llgo` (Public)**: `//llgo:cdecl`, `//llgo:stdcall`, `//llgo:link`, `//llgo:nonblocking`, and `llgo.file` / `llgo.line`.
   - **`llgointernal` (Internal)**: `//llgointernal:tls` (#2807), `//llgointernal:gls` (#2532), `//llgointernal:weak`, and `llgointernal.syscall` (runtime/stdlib-only primitives).
2. **Strict Package-Scope Enforcement**:
   - `llgo` is permitted in any package (`ScopeUser`, `ScopeStdPatch`, `ScopeRuntime`).
   - `llgointernal` and restricted `//go:cgo_import_dynamic` (1-/2-argument forms without a library) / `//go:cgo_import_static` / `//go:cgo_ldflag` directives are permitted **ONLY** in **LLGo runtime implementation packages (`ScopeRuntime`), GOROOT standard-library packages (`ScopeStdPatch`, covering unmodified stdlib, stdlib-vendored packages such as `vendor/golang.org/x/sys/cpu`, and stdlib overlays/patches), and `cmd/cgo`-generated files** (matching Go's `cmd/compile`, 3-argument `//go:cgo_import_dynamic local remote "library"` with a validated library name is also permitted in `ScopeUser`, as used by `golang.org/x/sys/unix`). Any `//llgointernal:*` directive or `llgointernal.*` link target in user or third-party module code (`ScopeUser`) is rejected during directive parsing (`d.AllowedIn(scope) == false`) with a compile-time diagnostic (`LLGO0103` / `LLGO0203`).
   - **Trust-Boundary Note**: Matching Go's own `-std` boundary, `GOROOT` is treated as trusted toolchain input (note that `GOROOT` is environment-controllable, so untrusted callers must not control `GOROOT`).

### 4.1 Cross-Language Interop & Intrinsic Link Targets
- **C & C++ Bindings (`C.<sym>`, `stdcall.<sym>`)**: Supports plain C symbols, mangled C++ symbols (e.g., Itanium/MSVC mangling via `//go:linkname` or `//llgo:link`), `structs.HostLayout`, companion `.c`/`.cc`/`.cpp`/`.cxx`/`.S`/`.m`/`.mm` sibling sources compiled with `#cgo CFLAGS`/`CXXFLAGS`, and seamless C++ exception/`noexcept` isolation via DWARF EH + per-site `CFence`. Python interop uses CPython C API via `C.*` bindings (`py.*` link targets are explicitly rejected with `LLGO0106`).
- **Dynamic LLVM Intrinsics (`llvm.<name>`)**: Parsed as `LinkOriginLLVM` (`LLVMIntrinsicSpec`) for both portable (`llvm.ctpop`, `llvm.fshl`, `llvm.memcpy`, ...) and target-specific (`llvm.aarch64.*`, `llvm.x86.*`, `llvm.wasm.*`) intrinsics, lowered to `lir.OpLLVMIntrinsic` and dynamically resolved via `llvm::Intrinsic::lookupIntrinsicID` in Stage 7.

---

## 5. Workspace, Overlay & Native Source Discovery Rules

- Supports `go.mod` (`go`, `toolchain`, `require`, `replace`, `exclude`), `go.work` (`use`, `replace`), `vendor/modules.txt`, `-mod=readonly|vendor|mod`, `-modfile`, and `$GOMODCACHE` case-escaped paths (`!a`) using `golang.org/x/mod/modfile`, `golang.org/x/mod/module`, and `go/build/constraint`.
- **Streaming `Config.LoadGraph` vs. Full `Config.Load`**: `internal/dag` calls `Config.LoadGraph` (5–20 ms metadata/file DAG only), streams Stage 1 → Stage 2 per package, and drops `*ast.File` and `*gotypes.Info` right after Stage 2; external tools (`xgo`, `llcppg`, IDEs) call `Config.Load` with `LoadMode` flags.
- Virtual overlays (`map[string][]byte` + `-overlay <json>`) power `internal/runtime/overlay` (`runtime`, `plugin`, `runtime/cgo`), `#cgo llgo` preprocessing, and programmatic callers (`build.Config.Overlay`).
- Standard Go file filtering (`GOOS`/`GOARCH` filename suffixes, `//go:build` constraints, `llgo` build tag, `internal/` visibility, `_test.go` internal/external test separation).
- **`//go:embed` Pattern Expansion**: Expands `embed.FS` / `string` / `[]byte` patterns (synthesizing parent directory entries and hashing content into L1 cache keys).
- **Sibling Native Sources & Headers**: Auto-discovers `.c`, `.cc`, `.cpp`, `.cxx`, `.S`, `.m`, `.mm`, `.asm` sibling files in package directories (keeping lowercase `.s` strictly as Go Plan 9 assembly; invoking C++ mode for `.cc`/`.cpp`/`.cxx`/`.mm` with `CPPFLAGS` — including `#cgo pkg-config:` `--cflags`, matching stock `cmd/go` — plus `#cgo CXXFLAGS`, while keeping C-only `#cgo CFLAGS` isolated to C units) and hashes sibling `.h`/`.hh`/`.hpp`/`.hxx` headers into package cache digests.
- **Plan 9 Assembly `GLOBL` Discovery**: Scans `.s` files for `GLOBL` symbols so Go stub variable declarations backed by assembly globals never emit duplicate zero-init definitions.
- **Darwin Framework Auto-Extraction**: Scans `//go:cgo_import_dynamic` directives (e.g., `crypto/x509/internal/macos`, `net`) for `/System/Library/Frameworks/<Name>.framework/...` and records `-framework <Name>` for Stage 7 linking.
- **Go 1.21+ Lexical Package Initialization Order (`#3576`, [packages/packages.go](../../packages/packages.go), [topo_order_test.go](../../packages/topo_order_test.go))**: `Graph.TopologicalOrder()` orders packages using Kahn's algorithm with a lexical ready-set min-heap, repeatedly selecting the lexicographically smallest package whose imports have all been emitted to match Go 1.21+ initialization semantics.
- **Differential Verification Harness**: CI continuously diffs `packages.Config.LoadGraph` against `go list -json` across `go.work`, `replace`, `vendor`, and stdlib packages.

---

## 6. `#cgo llgo` Directive Design (Verified Compatible with Stock Go 1.27.4)

Because `go/build`'s `saveCgo()` cuts on `:` **before** evaluating build tags and skips unmatched lines immediately, both forms below are **100% accepted by `go build`, `go vet`, and `go list`** when placed inside an `import "C"` preamble:

1. **Primary structured form (`#3339`)**:
   ```c
   // #cgo llgo[,constraints] llvm-config: [--link-shared | --link-static] [component ...]
   ```
   Expands automatically to `CPPFLAGS`, `CXXFLAGS`, and `LDFLAGS` (normalizing Windows `.lib`/`-LIBPATH:` flags).
2. **Variable-expansion form**:
   ```c
   // #cgo llgo[,constraints] CFLAGS:  ${llvm-config --cflags}
   // #cgo llgo[,constraints] LDFLAGS: ${llvm-config --ldflags --libs core}
   ```
   - Must reside inside an `import "C"` preamble; every OR-clause in build constraints must require `llgo`; colon `:` is mandatory.
   - `${...}` expansion is strictly whitelisted to `llvm-config` and `pkg-config`, executed directly via `exec.Command` (never `/bin/sh`), honoring `LLGO_LLVM_CONFIG` → `LLVM_CONFIG` → `PATH`; any error aborts with `file:line`, full argv, and stderr.
3. **Standard Go 1.21+ `#cgo noescape <fn>` and `#cgo nocallback <fn>`**:
   - Colon-less `#cgo noescape` automatically attaches `//go:noescape` to the direct C binding for Stage 4 escape analysis.
   - `#cgo nocallback` marks the C function callback-free, skipping per-site C-boundary unwind fence (`CFence`) generation completely.
4. **Zero-CGo Fast Path for Flag-Only `import "C"`**:
   - When `cgo.IsFlagOnly()` is true (empty C code body and zero `C.<ident>` references in Go AST, e.g., pure `//go:linkname ... C.foo` binding packages replacing `LLGoPackage`), `internal/parser` harvests the resolved flags directly and **bypasses `cmd/cgo` completely** — zero CGo build/runtime overhead while remaining 100% valid Go.

---

## 7. Semantic Validation Rules (`types/`) & Zero-Overhead Direct CGo (`internal/cgo`)

### 7.1 Type Checker Validation Rules (`types.Config.Check`)
1. **Native Function Pointer Types (`cdecl` / `stdcall`)**: Enforces calling-convention agreement across assignments, conversions, parameters, returns, and cross-package imports; rejects capturing Go closures, non-Windows `stdcall`, and variadic `stdcall`.
2. **`structs.HostLayout`**: Recognized by canonical package path + type identity (including aliases, anonymous structs, and concrete generic instantiations); exposed cleanly as `t.HasHostLayout()` and `t.Layout()` without narrowing addressable Go field storage widths.
3. **`//go:linkname` & `//llgo:link` (`#2879`, `#3551`, `#3561`, `#3562`)**:
   - `C.<sym>` / `stdcall.<sym>` func with body = export; prototype = external import.
   - `C.<sym>` / `stdcall.<sym>` var = external storage (Go initializer rejected); unprefixed var = Go `gc` merge rules (shared zero-init, conflicting non-zero static init rejected).
   - `//llgo:link` method receiver compatibility with target parameter 0; non-variadic external `//llgo:link` C/stdcall methods automatically synthesize both a bodyless native declaration for direct zero-overhead `OpForeignCall` sites and a Go-ABI forwarding wrapper (`buildForeignMethodWrapper` in [internal/goir/build_expr_cinterop.go](../../internal/goir/build_expr_cinterop.go)) so method expressions, interface itables, devirtualization, and `reflect.MethodByName` work seamlessly (`#3561`). Promoted and auto-deref `MethodExpr` calls to variadic C methods (`Wrap.Printf`, `(*Wrap).Printf`, `WrapPtr.Printf`, multi-level embedding, small & `>64 B` aggregates, cross-package promoted methods) forward directly to `OpForeignCall` in [internal/goir/build_call_cvariadic.go](../../internal/goir/build_call_cvariadic.go) without synthesizing Go-ABI `$expr` thunks or `[]any` packing (`#3568`).
   - Direct `github.com/goplus/lib/c.Func(cFn)` calls lower to zero-overhead raw C symbol addresses (`tryLowerRawCFuncPtrCall`), while ordinary `any(cFn)` / `reflect.ValueOf(cFn)` / `reflect.Call` boxing routes through Go-ABI `$gowrap$fval` wrappers (`#3561`).
   - Cross-package Go `gc`-style `//go:linkname` method targets (`pkg.Type.Method`, `pkg.(*Type).Method`, and `"simd/archsimd.Type.Method"`) canonicalize to LLGo method symbols in [internal/goir/link_sym.go](../../internal/goir/link_sym.go) (`#3562`, `#3563`); `__llgo_va_list ...any` is allowed only as the final parameter on `C.*` declarations.
4. **`//go:nointerface` Directive (`#3577`, [directive/parse_go.go](../../directive/parse_go.go), [types/nointerface_test.go](../../types/nointerface_test.go))**: Parsed in `directive`, persisted in `types` L1 `ExportData` (`Object.IsNoInterface()`), propagated via `PolicyNoInterface` and `FuncSummary.NoInterface` through GoIR/IPA/devirtualize, and omitted (including generic and promoted embedded methods) from runtime RTTI `UncommonType` method tables and static itables while keeping direct calls, method expressions, and method values intact.
5. **Write-Barrier & System-Stack Directives (`#3600`, [directive/parse_go.go](../../directive/parse_go.go), [internal/goir/build.go](../../internal/goir/build.go))**: `//go:nowritebarrier`, `//go:nowritebarrierrec`, `//go:yeswritebarrierrec`, and `//go:systemstack` are parsed exclusively in `directive/` (`KindGoNoWriteBarrier`, `KindGoNoWriteBarrierRec`, `KindGoYesWriteBarrierRec`, `KindGoSystemStack`) with standard `cmd/compile` function-pragma attachment rules (tolerating detached blank-line comments and trailing inline comments while rejecting non-function/in-body attachments with `LLGO0102`), lowered directly into `goir.FuncPolicy` (`PolicyNoWriteBarrier`, `PolicyNoWriteBarrierRec`, `PolicyYesWriteBarrierRec`, `PolicyNoLoopPreempt`) without keeping body-local flags in L1 `ExportData`, and guarded against raw comment-scanning regressions by [internal/audit/directive_single_source_audit_test.go](../../internal/audit/directive_single_source_audit_test.go).
6. **Binary L1 `ExportData` Cache**: Serializes `go/types` export data + LLGo extension metadata (format **v7** in [types/export.go](../../types/export.go), preserving `//go:nointerface` metadata `#3577` and predeclared `byte`/`rune` aliases via `encTypeAlias` `#3568` across warm L1 reloads) so downstream packages never re-parse or re-typecheck upstream sources.

### 7.2 Zero-Overhead Direct CGo (`internal/cgo`)
For packages that actually reference `C.<ident>` or `//export`:
1. **Classic & Go 1.28 `-binding` Dual Mode**: Invokes matched GOROOT `pkg/tool/<os>_<arch>/cgo` on the preprocessed `#cgo llgo` overlay (no `go` driver binary required), supporting classic `_cgo_gotypes.go + *.cgo2.c` and Go 1.28 `cgo -binding` (`_cgo_gotypes.go + _cgo_trampolines.s`, with graceful fallback).
2. **Direct C-ABI Rewriting & Binding Synthesis**: Rewrites `import "C"` references into target-accurate Go primitives (`C.long` LP64/LLP64/ILP32, `C.size_t` -> `uint64`/`uint32`, `C.char` signedness) and emits direct `//llgo:link _Cfunc_<sym> C.<sym>` declarations (plus `_llgo_cgo_static_<sym>` direct C-ABI forwarding entry points for `static` preamble helpers), completely eliminating `_cgo_frame` struct packing and `_cgo_runtime_cgocall`.
3. **Per-Call-Site Unwind Fence, 0-Callback Elision & Allowlist Integration**: Emits per-site 4-byte epoch checks (`site != __llgo_cfence_safe_token`) routing only first-call probes and unsafe libraries to a cold `noinline` fence helper; `obj.IsNoCallback()`, `spec.IsAllowlistedNonBlocking()`, `spec.IsNoCFence()`, `obj.IsNonBlocking()`, and closed-world 0-callback programs (`facts.HasCCallback() == false` and `!PluginHostOpenWorld`, [internal/lower/cgo_call.go](../../internal/lower/cgo_call.go), `#3561`) emit zero `$cfence` overhead.
4. **`_cgoCheckPointer` Closure Elision (`RewriteCgo1Go`)**: Unwraps `cmd/cgo`'s synthetic `func() R { _cgoCheckPointer(...); return _Cfunc_f(...) }()` IIFE closures directly into `_Cfunc_f(...)`, eliminating stack closure construction and cross-package inlining blockers.
5. **Automatic Static Leaf/Nonblocking Inference & Guarded Header Probing (`#3597`, `#3599`, [internal/cgo/nonblocking_infer.go](../../internal/cgo/nonblocking_infer.go), [internal/cgo/nonblocking_parse.go](../../internal/cgo/nonblocking_parse.go), [internal/cgo/probe.go](../../internal/cgo/probe.go))**:
   - Statically proves `import "C"` inline preamble helpers nonblocking iff their body and transitive preamble callees form an acyclic call DAG with zero loops/backedges, indirect calls, function-pointer parameters (direct or typedef), inline assembly, blocking/unknown/Go-export callees, weak/alias/`returns_twice`/`extern inline` definitions, atomics, or C++/`setjmp` constructs, reusing existing `ClangHeaderProbe` preprocessing via a preamble sentinel at zero extra Clang invocations and emitting `//llgo:nonblocking` on proven bindings (`LinkBinding.InferredNonBlocking`).
   - `ClangHeaderProbe` preserves `#if`/`#ifdef`/`#ifndef` include guards by leaving preamble `#include` directives in place and inserting `preambleProbeSentinel` at conditional depth 0 after the leading preprocessor prefix while excluding guarded includes from top-level `PreambleDecls.Includes`.
6. **IPA-Proven Pure-Leaf C-Callback Zero-Guard Fast Path & Nonblocking Fail-Fast (`#3595`, [internal/lower/cgo_callback.go](../../internal/lower/cgo_callback.go), [internal/lower/cgo_callback_leaf.go](../../internal/lower/cgo_callback_leaf.go), [internal/irgate/cgo_callback_fastpath_gate_test.go](../../internal/irgate/cgo_callback_fastpath_gate_test.go))**: Distinguishes externally callable exported C-ABI symbols (`//export`, `//go:linkname ... C.*`/`stdcall.*` with body — always retaining full `cgocallbackEnter(0)` / `Exit` / `Unwind` with `expectInC=0`) from internal Go→C callback trampolines (`$ctram.cdecl`/`$ctram.stdcall`). Pure-leaf trampolines take `cbGuardZeroDirect` (zero runtime guards, shadow frames, EH landingpads, or TLS reload) or `cbGuardZeroColdTrap` (zero normal-path guards, redirecting cold zero-heap-pointer runtime traps such as `runtime.checkNil` to out-of-line `__llgo.ctrap.<sym>` thunks that execute full `cgocallbackEnter(1)` / `Unwind`), while non-leaf trampolines retain `cbGuardFull` with default-on `cgocallbackEnter(1)` (`expectInC=1`) runtime fail-fast detection when a Go callback is erroneously invoked through a `//llgo:nonblocking` C declaration.
7. **Directive & Cross-Target CGo Verification Gates (`#3557`, `#3561`, `#3566`, `#3595`)**: [directive/coverage_test.go](../../directive/coverage_test.go), [internal/irgate/cgo_crosstarget_ir_test.go](../../internal/irgate/cgo_crosstarget_ir_test.go), [internal/irgate/cgo_callback_fastpath_gate_test.go](../../internal/irgate/cgo_callback_fastpath_gate_test.go), and the normalized `cgo_cinterop.ir.snap` golden snapshot gate under `internal/irgate/testdata/ir_snapshots/` guard directive handling and cross-target CGo IR lowering.

---

## 8. Stage 1.5 Entry Specialization

After graph discovery, the build DAG may invoke `internal/specialize` on the entry package before scheduling dependency Stage 1-2 bodies to specialize statically provable uses of `fmt`, `encoding/binary`, and `encoding/json` (pruning transitive `reflect` and unused stdlib subgraphs when no non-specialized references remain). Ambiguous calls, shadowed package or builtin identifiers, complex format verbs, custom marshalers, blank/dot/linkname imports, and unsupported inputs conservatively retain the original graph and normal compiler diagnostics.

The `internal/specialize` layer is implemented and wired directly into [internal/dag/driver_frontend.go](../../internal/dag/driver_frontend.go) under the strict layer boundary allowing imports only from stdlib plus `diag`, `directive`, `target`, `types`, and `packages`. Alongside entry specialization, [internal/dag/driver_frontend.go](../../internal/dag/driver_frontend.go) invokes pure-stdlib [internal/midway](../../internal/midway/rewrite.go) (`#3563`) for portable Go 1.27 `simd` specialization (`__llgo_simd0`, `__llgo_simd128`, `__llgo_simd256`, `__llgo_simd512` variants with inline `recover()` dispatch and `//go:embed` preservation) and pure-stdlib [internal/cover](../../internal/cover/cover.go) (`#3569`) for AST-level `-cover` instrumentation overlays. By default, `fmt.Print`/`Println`/`Printf` specialize through `os.Stdout.WriteString` (retaining `"os"` in the pruned entry imports) to preserve Go stdout, `os.Stdout` reassignment, byte-count, and write-error semantics while pruning `fmt`, `reflect`, and `strconv`; the build driver enables `Options.DirectStdout` for discarded print calls when no non-`fmt` package imports `"os"`. When rewrites occur, `internal/specialize` attaches the rewritten source overlays and any synthesized companion helper file directly to the cloned entry node's `GoFiles`/`SourceOverlay` (with updated `Imports`) and invokes `packages.Graph.Prune`, keeping the union reachable from all original root IDs including test variants and side-effect imports. Both L1 keys and compilation read the same effective bytes (entry override, then configured overlay, then disk), a rewrite affects only that build's graph, and untouched entry files reuse the already-parsed AST without re-parsing (`#3509`).

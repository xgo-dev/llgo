# Automatic cross-package inlining

LLGo makes small Go function and method bodies available to LLVM in importing
packages, including when the defining package's backend archive is cached. This
follows Go's cross-package inline model: the caller needs the body as well as the
declaration. Cold builds construct dependency Go SSA. With frontend caching
enabled (`LLGO_ESCAPE_CACHE=1`, with the build cache enabled and a supported
build mode; see [escape analysis](escape-analysis.md)), the driver restores
validated frontend facts and materializes eligible dependency bodies on demand
before lowering callers. Frontend preloading and backend import share the same
replacement-target resolver and reuse the existing frontend exports and SSA
loading path.

No new directive is introduced. `//go:noinline` prevents import and marks both
the defining function and importing declarations with LLVM `noinline`, including
when LTO later makes the definition visible. Functions and methods remain
defined in their original package for function values and calls that LLVM does
not inline. Importing a body does not force inlining by default: LLVM applies
its normal optimization-level, target and call-site cost policy.
Cross-package inlining therefore does not require LTO.

Selected helpers and profile-hot functions can carry LLVM `alwaysinline` on
the caller's imported copy, including with `-Os` and `-Oz`. In both cases the
compiler checks that the imported body is loop-free, including after source
replacement.
Imports are disabled at `-O0`, with debugger frames or shadow stacks, and for
declaration-only compilation. Functions that require a frame for `recover` or
stack inspection, and functions marked `//go:noinline`, remain out of line.

With Full LTO, the frontend skips optimization-body imports and leaves
cross-package inlining to the final linker, which sees the defining packages'
real bodies. This avoids changing optimization order through early inline
copies. Without LTO and with ThinLTO, the import policy below applies.

For Linux amd64 executables built with `-O3 -lto=full` through ELF LLD, calls
in unprofiled cyclic switch regions can receive LLVM 22's ordinary O3 inline
budget (250). Packages that receive hints request complete inline-cost analysis
at final link, including after an archive-cache hit. The hint decision participates
in the package fingerprint. Profile summaries, branch profiles and explicit
inline attributes remain authoritative. The same link profile aligns loops to
64 bytes and pads selected branches at 32-byte boundaries, excluding calls and
returns. This trades code size for dispatch performance.

To select an explicit inline budget, use, for example,
`LDFLAGS=-Wl,-mllvm,-inline-threshold=20`; this disables LLGo's switch-call hints
and their automatic complete-cost flag. An explicit LLVM layout option, such as
`LDFLAGS=-Wl,-mllvm,-align-loops=16`, replaces the automatic loop/branch layout
settings. Ordinary C flags and library paths do not disable these policies.
Other optimization levels, Thin/off LTO and explicitly selected alternate
linkers retain their existing behavior.

## Small slice helpers within a package

LLGo considers this hint only at `-Os`, the host default. It examines each
package's own Go definitions, including those in dependencies and the standard
library. A leaf function must index a slice or reslice it with an explicit
bound. A whole-slice expression such as `s[:]` alone does not qualify.
Array indexing is also excluded.

Lowering can introduce nil and bounds checks with out-of-line panic calls.
LLVM charges these calls to the inline cost even when the caller simplifies
the common path. The `inlinehint` attribute lets LLVM use a higher threshold
at calls to the definition. Inlining can duplicate the failure paths and
increase machine-code size. LLVM decides at each call site, and the original
function entry remains available.

The body must be loop-free and fit the [`smallCheckedLeafMaxOps`](../cl/inline.go)
limit on non-debug Go SSA instructions. It may contain simple loads, stores,
integer or boolean operations, and slice `len` or `cap`. Calls to Go functions,
allocations and channel operations exclude a body. LLGo skips cgo-generated
entry points for C functions and macros. Other optimization levels, including
`-Oz` (the default for named targets), do not use this hint. Explicit profiles,
Full LTO, `//go:noinline`, debugger frames, shadow stacks and functions with
protected caller or recover frames retain their existing policies.

## Candidate and import limits

The initial frontend policy uses a budget of 80 SSA cost units per body,
charging a non-importable call an additional 57 units. A call to a loop-free
panic-only helper in the same package costs one extra unit, so bounds-check
helpers can qualify despite their panic branches. With a profile, eligible
loop-free hot bodies can use a budget of 512 units. Bodies containing a loop
still have a budget of 80 units. The module budget is 4096 with a profile and
1024 without one. A call to another candidate includes its body cost. These
frontend costs are independent of LLVM's call-site inlining decisions.
Inside `simd/archsimd`, direct intrinsic calls for unmasked array loads and
stores, bitcasts, comparisons, bitwise logic, uniform shifts and selection
cost one SSA instruction each.
These operations lower directly to vector IR. The ordinary body budget still
applies to both the Go helper and its portable bridge wrapper.
Each candidate's decision is cached once per compilation. Nested depth and
cycle analysis remains local to that candidate, so cache warmup order does not
change import decisions. Different candidates can be analyzed concurrently;
the shared cache lock only covers entry lookup and publication.

Discovery depth is limited to five. Value and pointer receiver methods use the
same budget and lowering as ordinary functions. A function with a natural
loop can be imported when all its back edges target the same conditional SSA
block. A `continue` may add a back edge to that block. A `for { ... }` with a
`break` can also qualify if its SSA header branches on the exit condition.
Distinct headers (as in nested or sequential loops) and unconditional SSA
headers remain ineligible. Each imported body counts once against the module
budget. LLVM decides whether to inline it at each call site, even with a hot
profile. Inlining can increase executable size by duplicating the loop.

The policy also excludes recursion, synthetic method wrappers,
generic declarations and instances, closure environments, goroutines,
defer/recover, and functions with pragmas that depend on retaining their call
frame. Bodies containing an explicit `panic` remain out of line to preserve
their frame in tracebacks.
Functions that need runtime caller frames or access package-owned
locality storage are also excluded. Missing bodies remain ordinary calls.
Declaration-only packages (`LLGoPackage = "decl"`) are excluded even when their
source contains a body: the build driver does not emit that body, and the real
implementation may be supplied by another module.
Imports are disabled at `-O0` and for shadow-stack and debugger-frame
instrumented builds. Guarded SIMD methods follow these import settings.
Their declarations carry the FMV marker, so callers can still select a
hardware instruction when their CPU guard permits it.

Source-patch imports require matching symbols and mapped parameter/result types.
Methods are resolved among the receiver's declared methods in the replacement
SSA package and must also match the mapped receiver type, including pointer
versus value receivers. Missing or incompatible replacement methods remain
ordinary calls; their original bodies are never used as a fallback.

## Profile-guided hot inlining

`-pgo=<path>` loads a pprof CPU profile. Relative paths resolve against the
invocation directory (after `-C`). With `-pgo=auto`, LLGo looks for
`default.pgo` in that directory. A missing automatic profile or an empty
profile leaves PGO disabled. PGO is off when the flag is omitted or set to
`off`. Go's default is `auto`, with discovery per main package.

Both raw protobuf and gzip-compressed profiles are supported. The encoded
and decompressed inputs are each limited to 256 MiB. The first declared
`samples/count` or `cpu/nanoseconds` column supplies the weight. A function
is hot when its leaf samples account for at least 1% of the total weight.
Package and receiver names are preserved, so methods on different types can
have different weights. This policy uses function weights. It does not use
Go's call-edge-based inlining or perform indirect-call devirtualization.

An eligible loop-free hot body of at most 400 SSA instructions can use the
larger import budget and receive
`alwaysinline` on the caller's imported copy. The defining package retains
its ordinary definition. The build cache includes the profile content digest.
Without a profile, the existing static rules select
`NewSlice2`, `NewSlice3Bounds`, `newSliceUnchecked`, and
`bytes.(*Buffer).tryGrowByReslice` when eligible.

## LLVM representation

Eligible direct cross-package calls queue normal function lowering into the
caller's module. The copy has `available_externally` linkage under the canonical
function name: it supplies optimization information without emitting another
real function definition. The defining package continues to own that symbol.
Imported copies do not duplicate function-info metadata. Function values keep
the canonical function address, whether or not a direct call is inlined.

## Validation

`benchmark/crossinline` compares value and pointer receiver calls with an
ordinary function control using the same computation. Run it with the same
optimization level and LTO setting on both compiler revisions; the ordinary
function already benefits from cross-package body import.
The microbenchmarks pass the final result to `runtime.KeepAlive`, retaining the
computation when LTO could otherwise eliminate an unread global sink.

`benchmark/crossinline/json` measures decoding, updating 64 records and encoding
the result. `benchmark/crossinline/template` renders 64 records into a
reused buffer, with parsing and initial buffer growth outside the timer. Both
programs also run independently and emit their complete output for comparison
with native Go. They use the built-in `print`/`println`; native Go writes this
output to stderr. Capture both streams, and check that the reference is nonempty:

```sh
go run ./benchmark/crossinline/json > go.out 2>&1 &&
    llgo run -Os ./benchmark/crossinline/json > llgo.out 2>&1 &&
    test -s go.out &&
    cmp go.out llgo.out
```

Use the same commands with `template` in place of `json`. These are library
workloads, not application-level benchmarks.
For compiler comparisons, alternate runs of prebuilt test binaries with the
same inputs and flags. Measure empty-cache and warmed-cache builds separately
with isolated LLGo backend caches; disabling the cache is not an empty-cache
build. Report executable size and code size alongside runtime and build time.

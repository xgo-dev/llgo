# Native sources in incremental LLGo builds

| Input | Producer | Reuse boundary |
|---|---|---|
| Go package and patched imports | Selected Go command, via go/packages | Rediscover the active files and imports. Certified dependencies can reuse LLGo type exports, SSA summaries and archives. |
| Classic cgo Go declarations | Go's cgo tool and its configured C driver | Certify the preamble inputs before type checking. A changed input refreshes the affected package's generated Go files. |
| cgo preambles, selected native sources and explicit `LLGoFiles` | LLGo's target compiler | Share a package input plan between fingerprinting and compilation. Certified archive hits skip native emission. |
| Go 1.28 experimental binding declarations | Selected Go tool in binding mode | Produces rewritten Go files and a target-specific assembly trampoline. LLGo support requires both artifacts. |

## Classic cgo and LLGoFiles

A header outside a Go package directory can change a Go-visible C constant.
On Go 1.27.3 a warm `go list -compiled` returned the same generated Go files
after such an edit. Rebuilding only the C object would leave the old constant
in the typed Go program.

LLGo fingerprints the preambles with the C driver selected by the Go tool,
including macro definitions, transitive headers and effective preprocessing
arguments. It verifies the content of the recorded generated files. A miss
keys a package-specific Go query on the digest via `CGO_CPPFLAGS`. This
also works on read-only module-cache dependencies. If
the compiler wrapper cannot certify the inputs, the package is regenerated.
Coverage regeneration also incorporates the identity of these generated inputs.

For native emission LLGo uses the target compiler and the effective cgo or
`LLGoFiles` flags. The two compilers may select different headers.
The native plan includes C and C++ inputs selected by the Go driver,
preambles and explicit files. A file present in both lists produces one
LLGo translation unit with the package flags followed by its explicit flags.
Depfiles track transitive headers and earlier search-path candidates.
A package archive hit skips native compilation. After a package miss, eligible
single-output Clang invocations reuse one object per C, C++, or Objective-C
translation unit. The key includes the driver content, effective arguments,
target and working directory, preprocessed input, and raw source and header
digests. Concurrent producers coordinate on the object key. A changed header
invalidates its consumers. Forced builds, debug IR emission and options with
additional inputs or outputs use the ordinary compiler path.

The executable regression changes three external headers independently,
preserving size and mtime for each edit. Its observed sums are 6 (cold), 6
(archive hit), 9 (Go-visible C macro), 12 (C preamble function) and 15
(explicit native source also selected by cgo).
See [the integration test](../../cmd/compiler/build/cgo_test.go).

## Go 1.28 development toolchain

The observations below use Go revision `3fabb12ed431`. With the
`cgobindings` experiment active, the `cgobindings` build tag is true in
both `CGO_ENABLED=1` and `CGO_ENABLED=bindings`. Only the former enables
the `cgo` tag. LLGo's source patch selector and runtime audit follow the
selected toolchain's mode. Go performs file selection and handles invalid
combinations of binding pragmas and native sources.
[Go build constraints and executable fixtures](https://github.com/golang/go/blob/3fabb12ed4319bf21867d5ad5ff0032b9f21c8b1/src/cmd/go/testdata/script/cgo_binding.txt)

Binding declarations can be prepared ahead of time using `cgo -gen-binding`.
At build time the Go driver invokes `cgo -binding`. On Darwin arm64 a libc
`abs` executable built and ran with `CGO_ENABLED=bindings`,
`GOEXPERIMENT=runtimecgopurego,cgobindings` and `CC=/usr/bin/false`. The
driver generated rewritten Go files, `_cgo_gotypes.go` and
`_cgo_trampolines.s`. The assembly output was absent from the package's
`go list -compiled` source lists. It carries the foreign call frame and return
convention. [Go driver implementation](https://github.com/golang/go/blob/3fabb12ed4319bf21867d5ad5ff0032b9f21c8b1/src/cmd/go/internal/work/exec.go#L3785-L3829)

The LLGo trial on the same source toolchain stopped in the standard library's
Plan 9 assembly translation. Darwin arm64 encountered `VUMINV` in
`internal/bytealg/compare_arm64.s`; Darwin amd64 encountered an unsupported
tailcall argument in `lastindexbyte_amd64.s`. Both failures preceded binding
stub linkage. After the translation blockers, LLGo needs to collect or
reproduce the binding-mode assembly, validate argument and return layout,
dynamic symbol resolution and runtime stack transitions, and run cold and
warm executables. Test at least a scalar return, an aggregate, errno and an
indirect call per supported target. Share cached generated Go and assembly
outputs under the same key, including tool revision, target, selected sources
and linker directives.

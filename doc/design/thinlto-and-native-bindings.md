# Incremental native linking and Go 1.28 binding inputs

## Work retained by LLD

With the LLGo build cache enabled, a native Clang link using ThinLTO and
`-fuse-ld=lld` gives LLD a cache directory under the target's LLGo cache.
LLD can reuse compiled ThinLTO partitions when their bitcode and import
decisions still match. This applies to both links when LLGo embeds PCLN
metadata. The linker still resolves symbols, lays out the executable and
writes the output. Full LTO and ordinary object links require their own
measurements. An explicit linker cache, a response file or an alternate
linker selection takes precedence. Forced builds bypass the automatic cache.
[LLVM ThinLTO documentation](https://clang.llvm.org/docs/ThinLTO.html#incremental)

| Linker and format | LLGo option forwarded to the linker | Local verification |
|---|---|---|
| ld64.lld, Mach-O | `-cache_path_lto <dir>` | Built and ran an LLGo executable on Darwin arm64 |
| ld.lld, ELF | `--thinlto-cache-dir=<dir>` | Linked two x86-64 bitcode modules and disassembled the executable |
| ld.lld, MinGW PE | `--thinlto-cache-dir=<dir>` | Linked and disassembled a PE executable |
| lld-link, MSVC PE | `/lldltocache:<dir>` | Linked and disassembled a PE executable |

LLGo sets a default pruning policy of one week and 1 GiB per target
cache directory. An explicit linker cache directory or pruning policy takes
precedence. Run `llgo clean -cache` to remove the shared build cache, including
ThinLTO backend objects.

On Darwin arm64, build a program that prints 41 with `llgo build -lto=thin`,
change the constant to 42, then repeat the build. In the November 2026 LLVM
22 experiment the three runs printed 41, 42 and 42. The cache contained 26,
27 and 27 objects, respectively. The retained files kept their modification
times. For each of the three cross-linker fixtures the corresponding counts
were 2, 3 and 3. The executable hash changed on the edit and matched on the
repeat. These counts measure backend reuse. Linker wall time also includes
reading input indexes, symbol resolution, layout and output I/O.

## Native inputs and the Go 1.28 development toolchain

Classic cgo generates Go declarations using its selected C compiler. LLGo
also compiles selected native sources and explicit `LLGoFiles` with its
target compiler. An external header can affect a Go constant, an object, or
both. Track the selected files, compiler options and header contents at each
step to decide which outputs remain reusable.

Go revision `3fabb12ed431` additionally supports binding declarations and a
binding-only build mode. With the `cgobindings` experiment, both
`CGO_ENABLED=1` and `CGO_ENABLED=bindings` select the `cgobindings` tag.
Only the first selects the `cgo` tag. LLGo follows this distinction for
runtime source selection and source patches. Development version strings
use the selected Go language version for release tags and runtime layout.
[Go toolchain binding tests](https://github.com/golang/go/blob/3fabb12ed4319bf21867d5ad5ff0032b9f21c8b1/src/cmd/go/testdata/script/cgo_binding.txt)

A minimal binding declaration for libc is

```go
//go:build cgobindings

package main

import "C"

//cgo:func Abs abs libc
func Abs(x int32) int32
```

Add a main function in a separate file that checks `Abs(-42) == 42`. With the
pinned Go toolchain on Darwin arm64, run

```sh
export GOTOOLCHAIN=local CGO_ENABLED=bindings
export GOEXPERIMENT=runtimecgopurego,cgobindings CC=/usr/bin/false
go build -o reference .
./reference
go list -compiled -json .
mkdir -p gen
go tool cgo -objdir gen -binding binding.go main.go
```

The reference executable succeeded. The provider emitted rewritten Go files,
`_cgo_gotypes.go` and `_cgo_trampolines.s`. The trampoline did not appear in
the package file lists returned by `go list -compiled`. The generated calls
use `runtime.cgocall` and `_cgo_topofstack`. A binding provider for LLGo must
collect the complete generated unit, certify it per toolchain, target and
options, and implement the target call frame and stack/GC contract. Mixed
classic and binding packages also need end-to-end coverage.
[Go driver implementation](https://github.com/golang/go/blob/3fabb12ed4319bf21867d5ad5ff0032b9f21c8b1/src/cmd/go/internal/work/exec.go)

On the same arm64 fixture LLGo reached the standard library assembly
translator and stopped on `VUMINV` in `internal/bytealg/compare_arm64.s`,
before the foreign call could be linked or executed. Go 1.28 binding
execution on LLGo remains an open compatibility item.

# Third-party notices

LLGo is licensed under Apache License 2.0. The following components retain
their own licenses. The referenced license files are included in source
checkouts, release archives, and packaged distributions. The nested `runtime`
module carries its own copy of LLGo's Apache-2.0 license in `runtime/LICENSE`.

## TinyGo

LLGo contains source derived from the [TinyGo project](https://github.com/tinygo-org/tinygo):

- the conservative bare-metal collector in `runtime/internal/runtime/tinygogc/gc_tinygo.go`;
- firmware image support in `internal/firmware/esp.go`, `nrfutil.go`, `objcopy.go`, and `uf2.go`;
- the marked flashing-support portions of `internal/flash/flash.go`;
- serial monitoring and panic-location support in `internal/monitor/monitor.go`;
- target configurations and support files under `targets`.

Reference snapshots contemporaneous with the initial LLGo imports are:

- [runtime GC](https://github.com/tinygo-org/tinygo/tree/79ab77facd8b4d7ea39257f85d37f094f52770d2/src/runtime);
- [firmware builders](https://github.com/tinygo-org/tinygo/tree/3869f76887feef6c444308e7e1531b7cac1bbd10/builder);
- [monitor implementation](https://github.com/tinygo-org/tinygo/blob/020664591ab3a995d6d0aab5097c6fab838a925c/monitor.go);
- [initial target configuration import](https://github.com/tinygo-org/tinygo/tree/8c5886060f022a36768b5c29327759846021a868/targets).

The TinyGo-derived portions remain subject to the BSD 3-Clause License in
[`LICENSES/TinyGo-BSD-3-Clause.txt`](LICENSES/TinyGo-BSD-3-Clause.txt).
Independently written LLGo code remains subject to the repository's Apache
License 2.0.

## The Go project

LLGo distributes Go-derived target support under `targets/wasm_exec.js` and
selected compatibility tests.
The pure-Go `llgo` executable also contains the Go standard library and
packages from `golang.org/x/arch` and `golang.org/x/mod`. The authoritative
versions are recorded in `go.mod` and the executable's Go build information.

These portions are licensed under the Go project's BSD 3-Clause License in
[`LICENSES/Go-BSD-3-Clause.txt`](LICENSES/Go-BSD-3-Clause.txt).

## Source incorporated into LLGo

| Component | Distributed in | License |
| --- | --- | --- |
| `github.com/sigurn/crc16` and LLGo adaptations | `internal/crc16`, compiled CLI | [MIT](LICENSES/CRC16-MIT.txt) |
| `github.com/marcinbor85/gohex` and LLGo adaptations | `internal/gohex`, compiled CLI | [MIT](LICENSES/GoHex-MIT.txt) |
| `github.com/blakesmith/ar` and LLGo adaptations | `xtool/ar`, source and development tools | [MIT](LICENSES/BlakeSmith-AR-MIT.txt) |
| Hardware-vendor target support | marked files under `targets/device` and `targets/rp2040-boot-stage2.S` | [vendor notices](LICENSES/Target-Device-Notices.txt), including the [Nordic BSD license](LICENSES/Nordic-BSD-3-Clause.txt) |

The original file-level notices remain in the target support sources. Firmware
distributors must reproduce the applicable notices when those sources are
included in a firmware image.

## Go modules compiled into the llgo executable

The pure-Go NewGen `llgo` executable (`CGO_ENABLED=0`) is built directly from
`cmd/llgo`. This list covers the third-party Go modules compiled into the
shipped Darwin, Linux, and Windows executables; the authoritative dependency
versions are recorded in `go.mod`.

| Module | License |
| --- | --- |
| `github.com/xgo-dev/p9ir` | [Apache-2.0](LICENSE) |
| `golang.org/x/arch` and `golang.org/x/mod` | [BSD-3-Clause](LICENSES/Go-BSD-3-Clause.txt) |

## LLVM/Clang

Pure-Go NewGen LLGo release archives (`llgo<VERSION>.<OS>-<ARCH>.tar.gz` /
`.zip`), Linux `.deb`/`.rpm` packages, and container images distribute only the
statically compiled Go `llgo` binary (`CGO_ENABLED=0`), `targets/`,
documentation, and license texts. They do **not** bundle an LLVM/Clang payload
under `crosscompile/clang`, do **not** dynamically link `libLLVM`, and do
**not** bundle Windows runtime DLLs.

At compile and link time, `llgo` emits textual LLVM IR and invokes the user's
separately installed stock Clang (>= 16) and LLD toolchain (plus `pkg-config`
when `#cgo pkg-config:` directives are used) alongside Go (>= 1.24).
LLVM, Clang, LLD, libc++, libc++abi, libunwind, compiler-rt, and other
LLVM-project components are licensed under Apache License 2.0 with LLVM
Exceptions (reproduced for reference in
[`LICENSES/XGo-LLVM-Apache-2.0-WITH-LLVM-exception.txt`](LICENSES/XGo-LLVM-Apache-2.0-WITH-LLVM-exception.txt));
their upstream licenses apply to those separate installations.

## Components downloaded for cross-compilation

LLGo downloads the following components directly from their upstream release
locations when a selected target needs them. They are stored in the user's LLGo
cache; they are not vendored in this source tree. Their license files remain in
the extracted source or SDK directory.

The Go packages under `internal/crosscompile/compile/libc` and
`internal/crosscompile/compile/rtlib` are LLGo build manifests, not copies of
the C library sources. The manifest code itself is compiled into `llgo` and is
covered by LLGo's Apache-2.0 license. At cross-compilation time, those manifests
select files from the downloaded picolibc, ESP newlib, or compiler-rt tree and
build static archives in that same cached tree. The archives are then linked
into the target program, so they are not part of the `llgo` executable or LLGo
release archive, but their code can be incorporated into the resulting
firmware.

| Component | Download source | License location |
| --- | --- | --- |
| WASI SDK 25 | [`WebAssembly/wasi-sdk`](https://github.com/WebAssembly/wasi-sdk/releases/tag/wasi-sdk-25) | upstream `LICENSE` and license files in the SDK |
| picolibc/newlib sources | [`goplus/picolibc`](https://github.com/goplus/picolibc) | upstream `COPYING.picolibc` and `COPYING.NEWLIB` |
| ESP newlib sources | [`goplus/newlib`](https://github.com/goplus/newlib/tree/esp-4.3.0_20250211-patch7) | upstream `COPYING.NEWLIB` and applicable file notices |
| compiler-rt sources | [`goplus/compiler-rt@xtensa_release_22.1.4_20260903`](https://github.com/goplus/compiler-rt/tree/xtensa_release_22.1.4_20260903) | upstream `LICENSE.TXT` (Apache-2.0 WITH LLVM-exception) |

Firmware or other binaries built from downloaded C library sources may carry
their own redistribution requirements. Distributors of those outputs should
retain the applicable license and copyright notices from the cached source;
in particular, picolibc and ESP newlib use per-file notices collected by their
upstream `COPYING` files.

## WASI compact allocator

The WASI size link can use emmalloc from the wasi-libc revision
`574b88da481569b65a237cb80daf9a2d5aeaf82d` bundled with WASI SDK 25.
LLGo adapts the allocator for the compact single-mutator WASI link. The
allocator is distributed under the MIT or University of Illinois/NCSA license.
See `runtime/internal/runtime/tinygogc/_wasi_allocator/LICENSE`.

## External tools and system libraries

Stock Clang, LLD, Go, `pkg-config`, Emscripten, QEMU, OpenOCD, flashing
utilities, and platform SDK/system libraries are installed or provided
separately. LLGo may invoke or link generated programs against them, but does
not bundle them into its source tree or release archives. Their upstream
licenses therefore apply to the separate installations and to any redistributed
output that incorporates them; they are not relicensed by LLGo.

## Redistribution

Distributions containing the source, the `llgo` executable, or firmware linked
with third-party target support must retain or reproduce the applicable
copyright notices, license conditions, disclaimers, and NOTICE text described
above.

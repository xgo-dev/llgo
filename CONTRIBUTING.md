# Contributing to LLGo

Fork the repository and open a focused pull request against `xgo-dev/llgo:main`.
Discuss substantial language, runtime, or compatibility changes in an issue first.
For release installation, see the [README](README.md#how-to-install).

## Get the source

```sh
git clone https://github.com/xgo-dev/llgo.git
cd llgo
```

Run commands from the repository root unless shown otherwise. Use the versions
pinned in `.go-version`, the lockfile (`dev/pixi.lock`), and the
[dependency setup action](.github/actions/setup-deps/action.yml).

## Development environments

Use [Pixi](https://pixi.prefix.dev/latest/installation/) 0.81.0 or newer. It
provides Go and installs LLVM/Clang/LLD 23, pkg-config, and native libraries
from conda-forge in a single unified prefix. Configuration and lockfile live in
`dev/`.

From the repository root, enter the Pixi environment:

```sh
cd dev
pixi shell --locked
```

This starts the shell inside `dev/`. Return to the repository root:

```sh
cd ..
go run ./cmd/llgo version
go build ./cmd/llgo
```

The build creates `llgo` (`llgo.exe` on Windows). Type `exit` to leave the shell.

Daily checks run in [llgo-compat/ci](https://github.com/llgo-compat/ci) on Linux
amd64/arm64, macOS Intel/ARM64, and Windows amd64.

macOS requires the Xcode Command Line Tools (`xcode-select --install`). Windows
requires the Visual Studio C++ Build Tools with the Windows SDK and the
x86-64 C++ toolchain. Python, LLDB, cJSON, and cross-compilers are optional and
are not included in the environment.

Run the shared checks from the repository root in the development shell:

```sh
bash dev/check_devenv.sh
```

On PowerShell, use `.\dev\check_devenv.ps1`. The checks build LLGo, run a
compiled program, and exercise the native libraries.

For a single command without entering a shell, run from the repository root:

```sh
pixi run --manifest-path dev/pixi.toml --locked go run ./cmd/llgo version
```

The environment sets `GOFLAGS=-tags=byollvm`; include `byollvm` when overriding
`-tags`. Keep each host's Pixi environment local to that host.

To update Pixi dependencies, edit `dev/pixi.toml` and update its lockfile:

```sh
pixi update --manifest-path dev/pixi.toml
pixi install --manifest-path dev/pixi.toml --locked
```

Keep Pixi's Go major/minor version aligned with `.go-version`. Run the shared
checks in a new shell and commit configuration changes with their lockfile.

## Linux containers

Install Docker with Compose v2, then start a shell (pick one):

```bash
./dev/docker.sh amd64
./dev/docker.sh arm64
./dev/docker.sh i386
```

The amd64 image includes Python demo dependencies; arm64 and i386 use the
smaller base image.

Inside the container, run tests/builds using the repo scripts:

```bash
./dev/llgo.sh test ./...
./dev/llgo.sh test ./test

# WASI/WASM (wasip1/wasm)
./dev/llgo_wasm.sh build ./...
```

To run a command and exit:

```bash
./dev/docker.sh amd64 bash -lc './dev/llgo.sh test ./test'
```

## Manual development setup

Install the Go version in `.go-version`, then follow your platform's setup
below to install dependencies and build the checkout.

### Build dependencies

- [Go 1.27](https://go.dev) for building LLGo; CI validates user packages separately with Go 1.20 through Go 1.27
- [LLVM 23](https://llvm.org)
- [Clang 23](https://clang.llvm.org)
- [LLD 23](https://lld.llvm.org)
- [LLDB](https://lldb.llvm.org) (LLVM 23 packages on Linux/Windows; Xcode's Apple LLDB on macOS)
- [pkg-config 0.29+](https://gitlab.freedesktop.org/pkg-config/pkg-config)
- [bdwgc/libgc 8.2+](https://www.hboehm.info/gc/)
- [libffi](https://sourceware.org/libffi/)
- [OpenSSL 3.0+](https://www.openssl.org/)
- [zlib 1.2+](https://github.com/madler/zlib)
- [Python 3.12+](https://www.python.org) (optional, for [github.com/goplus/lib/py](https://pkg.go.dev/github.com/goplus/lib/py))

Tests and demos also use SQLite, cJSON, and libuv. Debugger checks need LLDB;
Python and target toolchains depend on the selected suites.

### macOS

<!-- embedme doc/_readme/scripts/install_macos.sh#L2-L1000 -->

```sh
brew update
brew install llvm@23 lld@23 bdw-gc openssl cjson libffi libuv pkg-config
brew install python@3.12 # optional
brew link --force --overwrite llvm@23 lld@23 libffi
./install.sh
```

Check that `llvm-config --version`, `clang -dumpversion`, and
`ld64.lld --version` on your `PATH` report the same LLVM 23 patch release.
An older Homebrew LLD can load a newer LLVM library and crash during Full LTO.
If the versions differ, run `brew upgrade llvm@23 lld@23` and check that
`PATH` selects the tools from those two formulae.

LLGo with LLVM 23 supports macOS SDKs through 27.x. By default it uses the
active SDK reported by `xcrun --sdk macosx --show-sdk-path`. If that SDK is
missing or unsupported, LLGo uses the newest supported SDK it can find.
Set `SDKROOT` to the path of a supported SDK to override automatic selection.
Use Xcode's LLDB or select another with `LLGO_LLDB`.

### Debian/Ubuntu

Install the build dependencies from the repository root:

<!-- embedme doc/_readme/scripts/install_ubuntu.sh#L2-L1000 -->

```sh
set -eu
llvm_key="$(mktemp)"
trap 'rm -f "$llvm_key"' EXIT
wget -4 --retry-on-host-error --tries=3 --timeout=15 --waitretry=2 -O "$llvm_key" https://apt.llvm.org/llvm-snapshot.gpg.key
sudo install -m 0644 "$llvm_key" /usr/share/keyrings/llvm-snapshot.asc
echo "deb [signed-by=/usr/share/keyrings/llvm-snapshot.asc] https://apt.llvm.org/$(lsb_release -cs)/ llvm-toolchain-$(lsb_release -cs)-23 main" | sudo tee /etc/apt/sources.list.d/llvm.list
sudo apt-get update
sudo apt-get install -y llvm-23-dev clang-23 libclang-23-dev lld-23 lldb-23 libunwind-23-dev libc++-23-dev pkg-config libgc-dev libssl-dev zlib1g-dev libffi-dev libcjson-dev libsqlite3-dev libuv1-dev
if [ "$(dpkg --print-architecture)" = amd64 ]; then
    sudo apt-get install -y libclang-rt-23-dev # LLVM instrumentation PGO runtime
fi
sudo apt-get install -y python3-dev # optional
./install.sh

```

### Alpine Linux

```sh
apk add go llvm23-dev clang23-dev lld23 lldb pkgconf gc-dev libunwind-dev openssl-dev zlib-dev libffi-dev cjson-dev sqlite-dev libuv-dev
if [ "$(apk --print-arch)" = x86_64 ]; then apk add clang23-rtlib; fi # LLVM instrumentation PGO runtime
apk add python3-dev # optional
apk add g++ # build only
export LLVM_CONFIG=/usr/lib/llvm23/bin/llvm-config
export CGO_CPPFLAGS="$($LLVM_CONFIG --cppflags)"
export CGO_CXXFLAGS=-std=c++17
export CGO_LDFLAGS="$($LLVM_CONFIG --ldflags) $($LLVM_CONFIG --libs all)"
./install.sh
```

### Fedora Linux

Fedora 45 provides LLVM 23.

```sh
sudo dnf install -y llvm-devel clang-devel lld lldb libcxx-devel llvm-libunwind-devel \
  pkgconf-pkg-config gc-devel openssl-devel libffi-devel libuv-devel \
  cjson-devel sqlite-devel zlib-ng-compat-devel
if [ "$(uname -m)" = x86_64 ]; then sudo dnf install -y compiler-rt; fi # LLVM instrumentation PGO runtime
llvm-config --version # must report 23.x
./install.sh
```

### Windows

Follow [WINDOWS.md](WINDOWS.md) for SDK/CRT and native libraries.
For an MSYS2 `CLANG64` source build, install LLVM 23 and its pkg-config metadata:

```sh
pacman -S --needed \
  mingw-w64-clang-x86_64-{clang,llvm,llvm-tools,lld,lldb,compiler-rt,libc++,libunwind} \
  mingw-w64-clang-x86_64-{gc,libffi,libuv,openssl,cjson,sqlite3,zlib,pkgconf}
test "$(llvm-config --version | cut -d. -f1)" = 23
pc_dir="$MINGW_PREFIX/lib/pkgconfig"
mkdir -p "$pc_dir"
printf '%s\n' \
  'Name: LLVM 23' \
  'Description: LLVM 23 host compiler and linker flags' \
  "Version: $(llvm-config --version)" \
  "Cflags: $(llvm-config --cflags)" \
  "Libs: $(llvm-config --ldflags --libs all --system-libs)" \
  > "$pc_dir/llvm-23.pc"
```

MSVC source builds need the full LLVM 23 development archive. The
[dependency setup action](.github/actions/setup-deps/action.yml) pins downloads
and configures LLDB and `llvm-23.pc`.

### Install a source checkout

From the configured checkout:

<!-- embedme doc/_readme/scripts/install_llgo.sh#L4-L4 -->

```sh
./install.sh
```

For local iteration, build and run the checkout as shown below.

## Work with the current checkout

Set `LLGO_ROOT` when invoking a custom-built compiler so it uses this checkout's
runtime and targets:

```sh
export LLGO_ROOT="$PWD"
go run ./cmd/llgo version
go build -o llgo ./cmd/llgo
./llgo run ./_demo/c/hello
```

On PowerShell, use `$env:LLGO_ROOT = (Get-Location).Path` and `./llgo.exe`.
The Pixi environment sets the checkout root. The Bash wrapper sets it
and builds the compiler before running:

```sh
./dev/llgo.sh version
```

See [dev/README.md](dev/README.md) for script options and test workflows.

## Choose tests for the change

Add a regression for changed behavior. Start with the affected test, then run
the relevant integration checks.

Compiler compatibility is checked against applicable upstream `GOROOT/test`
cases using the pinned Go toolchain. User packages are also checked with exact
Go 1.20 through Go 1.27 toolchains. Applicable differences belong in
[`xfail.yaml`](test/goroot/xfail.yaml); mechanisms outside LLGo's compatibility
goals belong in [`notapplicable.yaml`](test/goroot/notapplicable.yaml).

| Area | Validation entry points |
| --- | --- |
| Compiler and LLVM lowering | Go tests in `cl/`, `ssa/` and `internal/build/`; focused IR assertions where needed |
| Language and runtime behavior | LLGo execution tests in `test/go/` and `test/std/`; Go/LLGo comparisons in `_cmptest/` |
| Official Go cases and source versions | [GOROOT runner](test/goroot/README.md) and [versioned tests](dev/README.md#versioned-tests) |
| WASI threads, GC and exceptions | [WASI qualification](dev/wasm-wasi-validation.md), using the pinned [Wasmer installer](dev/install_wasmer.sh) |
| Browser and Wasm standard library | [Browser checks](dev/test_wasm_browser.sh), [stdlib audit](dev/wasmstdlib/README.md) and [debugger qualification](dev/browser-debugging.md#qualification) |
| Embedded targets and debuggers | [Target commands](doc/Embedded_Cmd.md), emulator fixtures in `_demo/embed/`, and [debugger tests](doc/debugging.md) |

For example, from the repository root in Bash:

```sh
export LLGO_ROOT="$PWD"
go test ./cl
./dev/llgo.sh test ./test/std/runtime
```

`runtime/` is a separate Go module: root-level `go test ./...` does not include
its host-side tests. Run affected host-testable packages with an explicit module
directory, such as `(cd runtime && go test ./internal/traceback)`, as well as the
relevant LLGo execution tests.

For broader checks, see [local CI](dev/README.md#local-ci) and the
[workflows](.github/workflows). Record whether you built, ran in an emulator,
or tested on a device.

## Maintain focused IR checks

Protect the compiler property under test with small handwritten `// LITTEST`
assertions. Declare target differences with explicit target matrices and
FileCheck prefixes. Runtime-output tests and IR checks protect different contracts.

Use `chore/litgen` for explicitly opted-in autogenerated snapshots. Review
generated changes and verify only the relevant scope; do not regenerate
unrelated checks. `chore/gentests` still maintains runtime-output and package
metadata goldens. See [test goldens](dev/README.md#refresh-test-goldens) for
the commands and conventions.

## Validate and describe the PR

- Format Go changes and run static analysis and tests for the affected packages.
- Check [coverage](doc/test-coverage.md), [benchmarks](benchmark/baseline/README.md),
  or [binary sizes](doc/size-report.md) when relevant.
- Run the [documentation checks](#documentation-checks) for documentation edits.
- Describe the behavior change and list validation commands, platforms, results,
  and any checks you could not run.

## Documentation checks

```sh
npx --yes embedme --verify README.md
npx --yes embedme --verify CONTRIBUTING.md
lychee --include-fragments README.md CONTRIBUTING.md dev/README.md
```

The [documentation workflow](.github/workflows/doc-link-checker.yml) runs these
checks. Edit embedded examples in `doc/_readme/scripts/` first; the
[installation workflow](.github/workflows/doc.yml) also executes those scripts.

Embedme treats a single-token `//` comment at the start of a fenced block as a filename. For examples starting with a directive such as `//llgo:cdecl`, place a real statement or a comment containing spaces first so the directive is not mistaken for a file reference.

## Repository tools

- [gentests](chore/gentests): refresh runtime-output and package-metadata goldens.
- [litgen](chore/litgen): maintain opted-in FileCheck snapshots in Go sources.

For local workflows and test-golden refresh commands, see [dev/README.md](dev/README.md#refresh-test-goldens).

Build the tools from the configured repository root:

```sh
go install -v ./cmd/...
go install -v ./chore/...
go install -C ./chore/check_std_symbols .
```

This also installs LLGo's standalone `llgo-compile` action runner in `GOBIN`.
It speaks a private protocol with the LLGo driver. Go's own compiler is
still available through `go tool compile`.

## Key modules

The compiler pipeline is `internal/build` → `cl` → `ssa` → LLVM.

| Location | Responsibility |
| --- | --- |
| `cmd/llgo/` | Compiler command and Go-compatible command interface |
| `internal/build/` | Package loading, toolchain selection, compilation and linking |
| `cl/` | Go package compilation and lowering to LLVM IR |
| `ssa/` | LLVM IR generation through Go SSA semantics and interfaces |
| `runtime/` | Runtime library, maintained as a separate Go module |
| `chore/` | Repository maintenance tools |
| `_demo/`, `_cmptest/` | User examples and Go/LLGo comparison programs; the leading `_` excludes them from standard Go package discovery |

# Using LLGo Windows releases

Choose the release matching your host architecture (`386`, `amd64`, or `arm64`).
Each architecture has one pure-Go ZIP archive (`llgo<VERSION>.windows-<ARCH>.zip`)
supporting both MSVC and MinGW toolchains; check the
[release assets](https://github.com/xgo-dev/llgo/releases) for the files
published in your version. Extract the archive and add its `bin` directory to
`PATH`, or use `install.ps1`.

The archive contains only the pure-Go `bin\llgo.exe` executable (`CGO_ENABLED=0`),
`targets\`, `README.md`, `LICENSE`, `THIRD_PARTY_NOTICES.md`, and `LICENSES\`.
It does **not** bundle `libLLVM`, Windows runtime DLLs, or an LLVM/ESP
`crosscompile\clang` payload. `llgo.exe` automatically discovers `targets\`
relative to its own executable path without requiring `LLGO_ROOT`.

The installer uses the OS architecture by default. Set `LLGO_ARCH=386` to
select the x86 archive on x64 Windows. Automatic development-dependency setup
for x86 is unavailable; its installer defaults to `LLGO_INSTALL_DEPS=0`.
Configure Go (>= 1.24) and a maintained i686 Clang/LLD toolchain separately.

The PowerShell installer (`install.ps1`) prepends LLGo's `bin` directory and,
when it installs dependencies, Go and native LLVM (or MSYS2) tool directories
to the current process and persistent user `PATH`. Set `LLGO_UPDATE_PATH=0`
before installing to leave the persistent user `PATH` unchanged; the installer
still updates its own process `PATH` to verify the installation.

| Operation | Additional requirements |
|---|---|
| `llgo version`, `llgo env`, `llgo ir` | None beyond `go` (>= 1.24) for loading standard-library packages; no bundled DLLs are required. |
| Compile native Windows programs | Go (>= 1.24), stock Clang and LLD (`clang.exe` + `lld-link.exe`, LLVM >= 16), and a matching MSVC SDK or MSYS2 MinGW sysroot. |
| Projects using `#cgo pkg-config:` | `pkg-config` on `PATH` (installed automatically for MinGW via MSYS2 `pkgconf`; optional/manual on MSVC, see below). |

## Versions and dependencies

LLGo requires:

- **Go >= 1.24** (`install.ps1` installs Go **1.27.0** by default when no compatible Go is on `PATH`).
- **Stock LLVM >= 16** (LLVM **23** recommended / CI-pinned) with `clang.exe` and `lld-link.exe` (`install.ps1` pins WinGet `LLVM.LLVM` **23.1.6** by default, supports overriding via `LLGO_LLVM_VERSION`, and logs the resolved `clang --version`).

Unlike legacy v1.x releases, pure-Go LLGo no longer requires BDWGC,
libffi, OpenSSL, libuv, zlib, cJSON, or SQLite to build standard Go programs.

## MSVC profile

1. Install **Visual Studio 2022 Build Tools** with C++ build tools and a Windows SDK. For ARM64, include the ARM64 compiler tools and SDK libraries.
2. Install stock **LLVM >= 16** (recommended: `winget install --id LLVM.LLVM --exact --version 23.1.6`). Set `LLGO_LLVM_VERSION` before running `install.ps1` to request a different WinGet version.
3. Install **Go >= 1.24**.
4. Enter the Visual Studio developer shell for the target architecture (providing `INCLUDE`, `LIB`, SDK tools, and CRT libraries) and ensure Go, `LLVM\bin`, and LLGo's `bin` directory are on `PATH`.

> **Breaking change from legacy v1.x (`vcpkg` / `pkg-config` on MSVC):**
> Because pure-Go LLGo builds do not depend on `bdw-gc`, `libffi`, or bundled
> C libraries, `install.ps1` intentionally no longer bootstraps `vcpkg` or
> creates an MSVC `pkg-config.cmd` wrapper by default. If your project uses
> `#cgo pkg-config:` directives on MSVC, install `pkgconf` (for example via
> `vcpkg` or MSYS2) and add a `pkg-config.cmd` wrapper as shown below.

## MinGW profile

Use MSYS2 **CLANG64** for `amd64` or **CLANGARM64** for `arm64`. Do not
substitute the GCC-based `MINGW64` environment for this LLVM profile.

When invoked with `LLGO_ABI=mingw` (or from a `CLANG64`/`CLANGARM64` shell),
`install.ps1` installs stock MSYS2 `clang`, `lld`, and lightweight `pkgconf`,
and writes a `pkg-config.cmd` wrapper under
`%USERPROFILE%\.llgo\profiles\windows-<ARCH>-mingw\bin`.

For ordinary PowerShell, add Go, LLGo, and `C:\msys64\clang64\bin` (or
`clangarm64\bin`) to `PATH`.

## pkg-config in PowerShell

LLGo invokes `pkg-config` when compiling packages with `#cgo pkg-config:`
directives. If only `pkgconf.exe` is installed, or you want to select one
profile's metadata explicitly, create `pkg-config.cmd` in a private tools
directory and add that directory to `PATH`.

MSVC/vcpkg:

```bat
@echo off
"C:\dev\vcpkg-installed\x64-windows\tools\pkgconf\pkgconf.exe" --dont-define-prefix "--with-path=C:\dev\vcpkg-installed\x64-windows\lib\pkgconfig" "--with-path=C:\dev\vcpkg-installed\x64-windows\share\pkgconfig" %*
```

MinGW/CLANG64:

```bat
@echo off
"C:\msys64\clang64\bin\pkgconf.exe" --define-prefix "--with-path=C:\msys64\clang64\lib\pkgconfig" %*
```

Use `--define-prefix` for MSYS2 packages in PowerShell so paths such as
`/clang64/include` relocate to the actual Windows installation. Do not copy
the vcpkg `--dont-define-prefix` setting into an MSYS2 environment.

## Check the activated environment

```powershell
go version
llgo version
llgo env
clang --version
llgo build -o hello.exe .
.\hello.exe
```

## WinGet packaging

The unified `XGo.LLGo` WinGet package exposes a portable `llgo` command alias
for both ABI targets. Candidate generation does not publish a package to the
public WinGet source; check publication status before using a package ID.

### Migrating an older WinGet installation

After the unified package is published, replace the installed legacy package once:

```powershell
# Confirm which old ID is installed; remove that ID (not both).
winget list --id XGo.LLGo --accept-source-agreements
winget uninstall --id XGo.LLGo.MSVC --exact
# For a MinGW installation, use XGo.LLGo.MinGW instead of XGo.LLGo.MSVC above.
winget install --id XGo.LLGo --exact
```

Future updates use `winget upgrade --id XGo.LLGo --exact`. Historical
ABI-suffixed release assets and manifests remain intact.

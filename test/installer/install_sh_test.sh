#!/usr/bin/env bash

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
export LLGO_INSTALLER_LIBRARY_ONLY=1
# shellcheck disable=SC1091
source "$root/install.sh"
export LLGO_GO_VERSION="$LLGO_GO_VERSION_DEFAULT"

fail() {
    printf 'install.sh test: %s\n' "$*" >&2
    exit 1
}

assert_equal() {
    [[ "$1" == "$2" ]] || fail "got '$1', want '$2'"
}

assert_equal "$(local_checkout_root)" "$root"
assert_equal "$(normalize_os Darwin)" darwin
assert_equal "$(normalize_os Linux)" linux
assert_equal "$(normalize_os MINGW64_NT-10.0-26100)" windows
assert_equal "$(normalize_os MSYS_NT-10.0-26100)" windows
assert_equal "$(normalize_arch x86_64)" amd64
assert_equal "$(normalize_arch AMD64)" amd64
assert_equal "$(normalize_arch aarch64)" arm64
assert_equal "$(normalize_arch i686)" 386
assert_equal "$(normalize_version v1.2.3-rc.1)" 1.2.3-rc.1
if normalize_version '../bad' >/dev/null 2>&1; then
    fail 'unsafe version was accepted'
fi
version_at_least go1.27.0 1.27.0 || fail 'equal Go version was rejected'
version_at_least go1.28.0 1.27.0 || fail 'newer Go version was rejected'
if version_at_least go1.26.9 1.27.0; then
    fail 'older Go version was accepted'
fi

# A small excerpt of go.dev/dl/?mode=json&include=all, including a compact
# file record where filename and checksum appear on the same line.
go_metadata="$root/test/installer/fixtures/go-releases.json"
assert_equal "$(go_archive_checksum "$go_metadata" go1.27.0.linux-amd64.tar.gz)" \
    675c26c449cbb18fc24b74650de1eabbae6e16f64326fd85a283fb3b58280685
assert_equal "$(go_archive_checksum "$go_metadata" go1.27.0.linux-arm64.tar.gz)" \
    51798d2c42d0e1c6ed7fd9f48728b4193abac9e8aad6dbac2fe96a81f5909bda
[[ -z "$(go_archive_checksum "$go_metadata" go1.27.0.linux-386.tar.gz)" ]] ||
    fail 'checksum parser accepted an unrelated archive'

temporary="$(mktemp -d "${TMPDIR:-/tmp}/llgo-installer-test.XXXXXXXX")"
trap 'rm -rf "$temporary"' EXIT

# Exercise the no-system-Go download path without fetching the large toolchain.
go_payload="$temporary/go-payload"
mkdir -p "$go_payload/go/bin"
printf '#!/usr/bin/env sh\nexit 0\n' >"$go_payload/go/bin/go"
chmod +x "$go_payload/go/bin/go"
printf '#!/usr/bin/env sh\nexit 0\n' >"$go_payload/go/bin/gofmt"
chmod +x "$go_payload/go/bin/gofmt"
go_archive="$temporary/go1.27.0.linux-amd64.tar.gz"
tar -czf "$go_archive" -C "$go_payload" go
go_checksum="$(sha256_file "$go_archive")"
go_test_metadata="$temporary/go-releases.json"
printf '[{"files":[{"filename":"go1.27.0.linux-amd64.tar.gz","sha256":"%s"}]}]\n' \
    "$go_checksum" >"$go_test_metadata"
(
    # shellcheck disable=SC2329 # install_official_go invokes this mock.
    download() {
        case "$1" in
            'https://go.dev/dl/?mode=json&include=all') cp "$go_test_metadata" "$2" ;;
            'https://go.dev/dl/go1.27.0.linux-amd64.tar.gz') cp "$go_archive" "$2" ;;
            *) return 1 ;;
        esac
    }
    install_official_go "$temporary/go-root" linux amd64
    [[ -x "$temporary/go-root/toolchains/go/1.27.0/linux-amd64/bin/go" ]] ||
        fail 'official Go installation did not promote the verified toolchain'
)

payload="$temporary/payload"
mkdir -p "$payload/bin" "$payload/targets"
printf '#!/usr/bin/env bash\nprintf "llgo version test\\n"\n' >"$payload/bin/llgo"
chmod +x "$payload/bin/llgo"
printf '{"goos":"wasip1","goarch":"wasm"}\n' >"$payload/targets/wasi.json"
archive="$temporary/llgo.tar.gz"
tar -czf "$archive" -C "$payload" .

legacy_payload="$temporary/legacy-payload"
mkdir -p "$legacy_payload/bin" "$legacy_payload/runtime"
printf '#!/usr/bin/env bash\nprintf "llgo version legacy\\n"\n' >"$legacy_payload/bin/llgo"
chmod +x "$legacy_payload/bin/llgo"
printf 'module github.com/xgo-dev/llgo/runtime\n' >"$legacy_payload/runtime/go.mod"
legacy_archive="$temporary/llgo-legacy.tar.gz"
tar -czf "$legacy_archive" -C "$legacy_payload" .

install_root="$temporary/root"
assert_equal "$(install_release "$install_root" linux amd64 v1.2.3 "$archive")" 1.2.3
assert_equal "$(readlink "$install_root/current")" versions/1.2.3/linux-amd64
assert_equal "$(readlink "$install_root/bin/llgo")" ../current/bin/llgo
"$install_root/bin/llgo" version >/dev/null
assert_equal "$(install_release "$install_root" linux amd64 v1.0.0 "$legacy_archive")" 1.0.0
assert_equal "$(install_release "$install_root" linux amd64 v1.2.3 "$archive")" 1.2.3
export LLGO_UPDATE_PATH=0
update_shell_path "$install_root"

profile_home="$temporary/home"
mkdir -p "$profile_home"
export LLGO_UPDATE_PATH=1
(
    export HOME="$profile_home"
    export SHELL=/bin/bash
    update_shell_path "$install_root"
    update_shell_path "$install_root"
    update_shell_path "$temporary/other-root"
) >/dev/null
[[ "$(grep -c '# LLGo installer' "$profile_home/.bashrc")" == 1 ]] ||
    fail 'shell profile retained a stale installation root'
grep -Fq "$temporary/other-root/bin" "$profile_home/.bashrc" ||
    fail 'shell profile was not updated to the new installation root'

assert_equal "$(install_release "$install_root" linux amd64 1.2.4 "$archive")" 1.2.4
assert_equal "$(readlink "$install_root/current")" versions/1.2.4/linux-amd64
[[ -x "$install_root/versions/1.2.3/linux-amd64/bin/llgo" ]] ||
    fail 'installing a new version removed the old version'

# Clang major version parsing and minimum LLVM 16 enforcement.
fake_clangs="$temporary/fake-clangs"
mkdir -p "$fake_clangs"
printf '#!/usr/bin/env sh\nprintf "Apple clang version 15.0.0 (clang-1500.3.9.4)\\nTarget: arm64-apple-darwin\\n"\n' >"$fake_clangs/apple-clang"
printf '#!/usr/bin/env sh\nprintf "Debian clang version 14.0.6\\nTarget: x86_64-pc-linux-gnu\\n"\n' >"$fake_clangs/clang-14"
printf '#!/usr/bin/env sh\nprintf "Debian clang version 16.0.6-15~deb12u1\\nTarget: x86_64-pc-linux-gnu\\n"\n' >"$fake_clangs/clang-16"
printf '#!/usr/bin/env sh\nprintf "Ubuntu clang version 18.1.3 (1ubuntu1)\\nTarget: aarch64-unknown-linux-gnu\\n"\n' >"$fake_clangs/clang-18"
chmod +x "$fake_clangs"/*
assert_equal "$(clang_major_version "$fake_clangs/apple-clang")" apple
assert_equal "$(clang_major_version "$fake_clangs/clang-14")" 14
assert_equal "$(clang_major_version "$fake_clangs/clang-16")" 16
assert_equal "$(clang_major_version "$fake_clangs/clang-18")" 18
clang_meets_min_version "$fake_clangs/apple-clang" || fail 'Apple clang was rejected'
clang_meets_min_version "$fake_clangs/clang-16" || fail 'clang 16 was rejected'
clang_meets_min_version "$fake_clangs/clang-18" || fail 'clang 18 was rejected'
if clang_meets_min_version "$fake_clangs/clang-14"; then
    fail 'clang 14 below LLVM 16 minimum was accepted'
fi

# macOS dependencies require Xcode Command Line Tools, not Homebrew.
(
    command_exists() { [[ "$1" != xcode-select ]]; }
    if (install_macos_dependencies) >"$temporary/no-xcode-select.log" 2>&1; then
        fail 'missing xcode-select was accepted'
    fi
    grep -Fq 'xcode-select is required' "$temporary/no-xcode-select.log" ||
        fail 'missing xcode-select was not explained'
)
(
    command_exists() { [[ "$1" != brew ]]; }
    xcode-select() {
        [[ "$1" == --install ]] || return 1
        printf '%s\n' "$1" >"$temporary/xcode-dialog"
    }
    if (install_macos_dependencies) >"$temporary/no-xcode.log" 2>&1; then
        fail 'installation continued before Xcode tools were installed'
    fi
    assert_equal "$(cat "$temporary/xcode-dialog")" --install
    grep -Fq 'then run the installer again' "$temporary/no-xcode.log" ||
        fail 'pending Xcode installation did not explain how to continue'
)
(
    command_exists() { [[ "$1" != brew ]]; }
    xcode-select() { return 0; }
    install_macos_dependencies
)

# Linux dependency resolution: Debian 12 falls back to versioned clang-16/lld-16
# and symlinks them into $root/bin; Ubuntu 24.04 uses stock clang/lld; Ubuntu
# 22.04 without clang >= 16 fails loudly; all distros include pkg-config/pkgconf.
(
    deb12_root="$temporary/deb12-root"
    deb12_sys="$temporary/deb12-sys"
    mkdir -p "$deb12_sys"
    cp "$fake_clangs/clang-16" "$deb12_sys/clang-16"
    printf '#!/usr/bin/env sh\nexit 0\n' >"$deb12_sys/ld.lld-16"
    printf '#!/usr/bin/env sh\nexit 0\n' >"$deb12_sys/lld-16"
    chmod +x "$deb12_sys"/*
    export PATH="$deb12_sys:$PATH"
    linux_distribution() { printf 'debian\n'; }
    apt-cache() {
        case "$2" in
            clang) printf '  Candidate: 1:14.0-55.7~deb12u1\n' ;;
            clang-16 | lld-16) printf '  Candidate: 1:16.0.6-15~deb12u1\n' ;;
            *) printf '  Candidate: (none)\n' ;;
        esac
    }
    run_as_root() { printf '%s\n' "$*" >>"$temporary/deb12-calls"; }
    install_linux_dependencies "$deb12_root"
    grep -Fq 'apt-get install -y clang-16 lld-16 pkg-config ca-certificates curl' "$temporary/deb12-calls" ||
        fail 'Debian 12 did not select versioned clang-16, lld-16, and pkg-config'
    [[ -L "$deb12_root/bin/clang" && -L "$deb12_root/bin/ld.lld" ]] ||
        fail 'Debian 12 versioned clang-16/ld.lld-16 were not linked into root/bin'
)
(
    linux_distribution() { printf 'ubuntu\n'; }
    apt-cache() {
        case "$2" in
            clang) printf '  Candidate: 1:18.0-59~exp2\n' ;;
            *) printf '  Candidate: (none)\n' ;;
        esac
    }
    run_as_root() { printf '%s\n' "$*" >>"$temporary/ubu24-calls"; }
    install_linux_dependencies "$temporary/ubu24-root"
    grep -Fq 'apt-get install -y clang lld pkg-config ca-certificates curl' "$temporary/ubu24-calls" ||
        fail 'Ubuntu 24.04 did not install stock clang, lld, and pkg-config'
)
(
    linux_distribution() { printf 'ubuntu\n'; }
    apt-cache() {
        case "$2" in
            clang) printf '  Candidate: 1:14.0-55~exp2\n' ;;
            *) printf '  Candidate: (none)\n' ;;
        esac
    }
    run_as_root() { return 0; }
    if (install_linux_dependencies "$temporary/ubu22-root") >"$temporary/ubu22.log" 2>&1; then
        fail 'Ubuntu 22.04 without clang >= 16 was accepted'
    fi
    grep -Fq 'apt.llvm.org' "$temporary/ubu22.log" ||
        fail 'Ubuntu 22.04 error did not mention apt.llvm.org'
)
(
    linux_distribution() { printf 'arch\n'; }
    run_as_root() { printf '%s\n' "$*" >"$temporary/pacman-calls"; }
    install_linux_dependencies >"$temporary/arch-output" 2>&1
    grep -Fq 'full unattended system upgrade' "$temporary/arch-output" ||
        fail 'Arch installation did not explain the full system upgrade'
    grep -Fq 'pacman -Syu --needed --noconfirm clang lld pkgconf ca-certificates curl' "$temporary/pacman-calls" ||
        fail 'Arch dependencies did not retain full-upgrade and clang/lld/pkgconf'
)

# Dependency cache marker checks: old v1/v3 markers and incomplete toolchains
# (clang < 16, missing lld, or missing pkg-config) must not short-circuit.
(
    dependency_calls=0
    mock_clang_ver=14
    mock_has_lld=0
    mock_has_pkgcfg=0
    install_linux_dependencies() {
        dependency_calls=$((dependency_calls + 1))
        mock_clang_ver=18
        mock_has_lld=1
        mock_has_pkgcfg=1
    }
    ensure_go() {
        dependency_calls=$((dependency_calls + 1))
    }
    system_go_is_compatible() { return 0; }
    command_exists() {
        case "$1" in
            clang) return 0 ;;
            ld.lld | lld) [[ "$mock_has_lld" == 1 ]] ;;
            pkg-config) [[ "$mock_has_pkgcfg" == 1 ]] ;;
            *) return 1 ;;
        esac
    }
    clang_major_version() { printf '%s\n' "$mock_clang_ver"; }

    dependency_root="$temporary/dependency-root"
    mkdir -p "$dependency_root/dependencies"
    touch "$dependency_root/dependencies/unix-v1-linux-amd64-go-$LLGO_GO_VERSION.complete"
    touch "$dependency_root/dependencies/unix-v3-linux-amd64-go-$LLGO_GO_VERSION.complete"
    # Even with a v4 marker already present, clang 14 must NOT short-circuit.
    touch "$dependency_root/dependencies/unix-v4-linux-amd64-go-$LLGO_GO_VERSION.complete"
    install_dependencies "$dependency_root" linux amd64
    assert_equal "$dependency_calls" 2

    # Now clang=18, lld=1, pkg-config=1 and v4 marker exists -> must short-circuit.
    install_dependencies "$dependency_root" linux amd64
    assert_equal "$dependency_calls" 2

    # Missing lld invalidates short-circuit.
    mock_has_lld=0
    install_dependencies "$dependency_root" linux amd64
    assert_equal "$dependency_calls" 4

    # Missing pkg-config invalidates short-circuit.
    mock_has_pkgcfg=0
    install_dependencies "$dependency_root" linux amd64
    assert_equal "$dependency_calls" 6
)

mock_bin="$temporary/mock-bin"
mkdir -p "$mock_bin"
cat >"$mock_bin/powershell.exe" <<'EOF'
#!/usr/bin/env bash
{
    printf 'abi=%s\n' "$LLGO_ABI"
    printf 'root=%s\n' "$LLGO_INSTALL_ROOT"
    printf 'version=%s\n' "$LLGO_VERSION"
    printf 'msystem=%s\n' "$MSYSTEM"
    printf 'module-path=%s\n' "${PSModulePath-unset}"
    printf 'args=%s\n' "$*"
} >"$LLGO_INSTALLER_TEST_CAPTURE"
cp "${!#}" "$LLGO_INSTALLER_TEST_CAPTURE.ps1"
EOF
chmod +x "$mock_bin/powershell.exe"
export PATH="$mock_bin:$PATH"
export MSYSTEM=CLANG64
export LLGO_VERSION=1.2.3
export LLGO_INSTALL_ROOT="$temporary/windows-root"
export LLGO_INSTALL_DEPS=0
export LLGO_UPDATE_PATH=0
export LLGO_INSTALLER_TEST_CAPTURE="$temporary/windows-installer.txt"
export PSModulePath='C:\Program Files\PowerShell\7\Modules'
install_windows_release ""
assert_equal "$PSModulePath" 'C:\Program Files\PowerShell\7\Modules'
grep -Fqx 'module-path=unset' "$LLGO_INSTALLER_TEST_CAPTURE" ||
    fail 'MSYS2 installer inherited the parent PowerShell module path'
grep -Fqx 'abi=mingw' "$LLGO_INSTALLER_TEST_CAPTURE" ||
    fail 'MSYS2 installer did not select MinGW'
grep -Fqx "root=$temporary/windows-root" "$LLGO_INSTALLER_TEST_CAPTURE" ||
    fail 'MSYS2 installer did not forward the installation root'
grep -Fqx 'version=1.2.3' "$LLGO_INSTALLER_TEST_CAPTURE" ||
    fail 'MSYS2 installer did not forward the requested version'
grep -Fq -- '-NoProfile -ExecutionPolicy Bypass -File ' "$LLGO_INSTALLER_TEST_CAPTURE" ||
    fail 'MSYS2 installer did not invoke PowerShell safely'

# The native delegate cannot configure MSYS2's filtered shell PATH for us.
msys_home="$temporary/msys-home"
mkdir -p "$msys_home"
(
    export HOME="$msys_home" SHELL=/bin/bash LLGO_UPDATE_PATH=1
    export GITHUB_PATH="$temporary/github-path"
    install_windows_release ""
    [[ ! -e "$GITHUB_PATH" ]] || fail 'shell wrapper duplicated native GITHUB_PATH entries'
) >/dev/null
for profile in "$msys_home/.bashrc" "$msys_home/.profile"; do
    grep -Fq "$temporary/windows-root/bin" "$profile" ||
        fail 'MSYS2 shell profile did not receive its own PATH entry'
done

# File entrypoints must use the matching checkout's PowerShell script, while
# piped entrypoints download it. Keep that network boundary deterministic and
# check which script reaches the delegate, even before install.ps1 is on main.
# shellcheck disable=SC2329 # The exported mocks run in the child Bash.
(
    uname() {
        printf 'MINGW64_NT-10.0-26100\n'
    }
    curl() {
        [[ "${!#}" == 'https://raw.githubusercontent.com/xgo-dev/llgo/main/install.ps1' ]] || return 1
        printf '%s\n' "${!#}" >"$LLGO_INSTALLER_TEST_CAPTURE.download"
        while [[ "$#" -gt 1 ]]; do
            if [[ "$1" == --output ]]; then
                cp "$LLGO_INSTALLER_TEST_PS1" "$2"
                return
            fi
            shift
        done
        return 1
    }
    export -f uname curl
    export LLGO_INSTALLER_LIBRARY_ONLY=0 LLGO_ARCHIVE_PATH="$archive"
    export LLGO_INSTALLER_TEST_PS1="$root/install.ps1"

    export LLGO_INSTALLER_TEST_CAPTURE="$temporary/windows-file"
    bash "$root/install.sh"
    [[ ! -e "$LLGO_INSTALLER_TEST_CAPTURE.download" ]] ||
        fail 'file entrypoint downloaded the companion instead of using this checkout'
    cmp "$root/install.ps1" "$LLGO_INSTALLER_TEST_CAPTURE.ps1"

    export LLGO_INSTALLER_TEST_CAPTURE="$temporary/windows-pipe"
    bash <"$root/install.sh"
    [[ -s "$LLGO_INSTALLER_TEST_CAPTURE.download" ]] ||
        fail 'piped entrypoint did not download its companion'
    cmp "$root/install.ps1" "$LLGO_INSTALLER_TEST_CAPTURE.ps1"
)

printf 'install.sh tests passed\n'

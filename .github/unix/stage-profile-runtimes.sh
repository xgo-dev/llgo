#!/usr/bin/env bash
# The .3 ESP payload predates native instrumentation support. Supply its
# missing profiles from the matching LLVM major pinned in dev/pixi.lock.
set -euo pipefail

stage=${1:-.release-toolchains}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

stage_profile() {
    local platform=$1 package=$2 digest=$3 library=$4
    test -x "$stage/$platform/bin/clang"
    local resource="lib/clang/23/lib/$library"
    local license="$stage/$platform/third-party-licenses/COMPILER-RT-LICENSE.txt"
    if [[ -s "$stage/$platform/$resource" && -s "$license" ]]; then
        return
    fi
    # A newer producer must carry its own host runtime.
    grep -Fxq 'payload_version=23.1.6_20261118.3' "$stage/$platform/LLGO-LLVM-MANIFEST.txt" || {
        echo "Missing native profile library or compiler-rt license in $platform" >&2
        return 1
    }
    curl --fail --location --retry 3 --output "$work/runtime.conda" \
        "https://conda.anaconda.org/conda-forge/noarch/$package.conda"
    echo "$digest  $work/runtime.conda" | sha256sum -c -
    unzip -p "$work/runtime.conda" "pkg-$package.tar.zst" > "$work/pkg.tar.zst"
    unzip -p "$work/runtime.conda" "info-$package.tar.zst" > "$work/info.tar.zst"
    tar -xOf "$work/pkg.tar.zst" "$resource" > "$work/profile.a"
    tar -xOf "$work/info.tar.zst" info/licenses/compiler-rt/LICENSE.TXT > "$work/LICENSE.txt"
    # The pinned conda and ESP packages ship the same compiler-rt license.
    # Preserve the producer notice when present, and repair an incomplete stage.
    if [[ -s "$license" ]]; then
        cmp "$work/LICENSE.txt" "$license"
    else
        install -d "$(dirname "$license")"
        install -m 0644 "$work/LICENSE.txt" "$license"
    fi
    install -m 0644 "$work/profile.a" "$stage/$platform/$resource"
}

stage_profile darwin/arm64 compiler-rt23_osx-arm64-23.1.7-hf777676_1 \
    7a584c49351a700b0472493f0063edeaefaff1975e3ca3e92287db4c26451083 darwin/libclang_rt.profile_osx.a
stage_profile linux/amd64 compiler-rt23_linux-64-23.1.7-h0e38de2_1 \
    2bf144ee2a957b04bd48de42fd56b6731e4f04f96f758b459a4dcf2203eab520 linux/libclang_rt.profile-x86_64.a

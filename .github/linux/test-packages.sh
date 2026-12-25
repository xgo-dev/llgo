#!/usr/bin/env bash
set -euo pipefail

packages=$(cd "${1:?package directory required}" && pwd)
arch=${2:?architecture required}
tests=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

deb_image="${LLGO_DEB_IMAGE:-ubuntu:24.04}"
rpm_image="${LLGO_RPM_IMAGE:-fedora:42}"

# Fresh distributions ensure package metadata and stock distro clang/lld work
# without third-party LLVM repositories.
for format in deb rpm; do
    package=("$packages"/*.linux-"$arch"."$format")
    test "${#package[@]}" = 1
    test -s "${package[0]}"
    if [[ "$format" == deb ]]; then
        image="$deb_image"
    else
        image="$rpm_image"
    fi
    docker run --rm --platform "linux/$arch" \
        -e DEBIAN_FRONTEND=noninteractive \
        -v "${package[0]}:/packages/llgo.$format:ro" \
        -v "$tests/..:/tests:ro" \
        "$image" bash -c '
            set -euo pipefail
            if [[ "$1" == deb ]]; then
                apt-get update
                apt-get install -y --no-install-recommends /packages/llgo.deb
                # Ubuntu 24.04 defaults golang-go to Go 1.22; install stock
                # golang-1.24-go when the distro default is older than Go 1.24.
                go_ver="$(go env GOVERSION 2>/dev/null || true)"
                if [[ ! "$go_ver" =~ ^go1\.(2[4-9]|[3-9][0-9]) ]]; then
                    apt-get install -y --no-install-recommends golang-1.24-go
                    export PATH="/usr/lib/go-1.24/bin:$PATH"
                fi
            else
                dnf install -y /packages/llgo.rpm
            fi
            bash /tests/linux/test-installed.sh
        ' bash "$format"
done

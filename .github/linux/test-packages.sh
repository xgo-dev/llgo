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
                # Ensure the DEB dependency itself selected Go >= 1.24 rather than
                # silently pulling Ubuntu 24.04 epoch-2 Go 1.22.
                dpkg_go="$(dpkg-query -W -f="\${Status} \${Version}\n" golang-go 2>/dev/null || true)"
                if grep -q "^install ok installed 2:1\.2[0-3]" <<<"$dpkg_go"; then
                    echo "DEB erroneously installed unsupported Go < 1.24 via golang-go" >&2
                    exit 1
                fi
            else
                dnf install -y /packages/llgo.rpm
            fi
            bash /tests/linux/test-installed.sh
        ' bash "$format"
done

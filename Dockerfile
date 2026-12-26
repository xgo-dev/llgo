# syntax=docker/dockerfile:1

ARG BASE_IMAGE=golang:1.27.0-bookworm
FROM ${BASE_IMAGE} AS unpack

ARG DIST_DIR=.dist
ARG TARGETOS=linux
ARG TARGETARCH

# Extract the tested DEB payload so Go comes from the pinned base image.
COPY ${DIST_DIR}/llgo*.${TARGETOS}-${TARGETARCH}.deb /tmp/
RUN set -eux; \
    set -- /tmp/llgo*.${TARGETOS}-${TARGETARCH}.deb; \
    test "$#" -eq 1; \
    dpkg-deb --extract "$1" /install

FROM ${BASE_IMAGE}

# Install pinned LLVM 23 (Clang 23 + LLD 23) and pkg-config from apt.llvm.org.
RUN set -eux; \
    apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
    && mkdir -p /usr/share/keyrings \
    && curl -4fsSL --retry 3 --retry-delay 2 --connect-timeout 15 \
        -o /usr/share/keyrings/llvm-snapshot.asc \
        https://apt.llvm.org/llvm-snapshot.gpg.key \
    && chmod 0644 /usr/share/keyrings/llvm-snapshot.asc \
    && . /etc/os-release \
    && echo "deb [signed-by=/usr/share/keyrings/llvm-snapshot.asc] https://apt.llvm.org/${VERSION_CODENAME}/ llvm-toolchain-${VERSION_CODENAME}-23 main" \
        > /etc/apt/sources.list.d/llvm-23.list \
    && apt-get update && apt-get install -y --no-install-recommends \
        clang-23 \
        lld-23 \
        pkg-config \
        ca-certificates \
    && ln -sfn /usr/bin/clang-23 /usr/bin/clang \
    && ln -sfn /usr/bin/clang++-23 /usr/bin/clang++ \
    && ln -sfn /usr/bin/ld.lld-23 /usr/bin/ld.lld \
    && ln -sfn /usr/bin/lld-23 /usr/bin/lld \
    && rm -rf /var/lib/apt/lists/*

COPY --from=unpack /install/ /
WORKDIR /workspace
CMD ["llgo", "version"]

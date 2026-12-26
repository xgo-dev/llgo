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

# Install stock Debian Clang (>= 16), LLD, and pkg-config without third-party apt repos.
RUN apt-get update && apt-get install -y --no-install-recommends \
        clang-16 \
        lld-16 \
        pkg-config \
        ca-certificates \
    && ln -sfn /usr/bin/clang-16 /usr/bin/clang \
    && ln -sfn /usr/bin/clang++-16 /usr/bin/clang++ \
    && ln -sfn /usr/bin/ld.lld-16 /usr/bin/ld.lld \
    && ln -sfn /usr/bin/lld-16 /usr/bin/lld \
    && rm -rf /var/lib/apt/lists/*

COPY --from=unpack /install/ /
WORKDIR /workspace
CMD ["llgo", "version"]

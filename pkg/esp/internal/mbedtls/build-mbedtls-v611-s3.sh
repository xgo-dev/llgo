#!/usr/bin/env bash
# Build the ESP32-S3 (Xtensa LX7) libmbedtls_llgo.a into _lib-s3 using the
# shared build script with the xtensa target selected.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
MBED_TARGET=xtensa MBED_MCPU=esp32s3 MBED_OUT_DIR="$SCRIPT_DIR/_lib-s3" \
    exec bash "$SCRIPT_DIR/build-mbedtls-v611-f.sh" "$@"

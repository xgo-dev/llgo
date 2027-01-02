#!/usr/bin/env bash
# Reproducibly build libmbedtls_llgo.a (RV32IMC, shared by ESP32-C3 and
# ESP32-S31) from local ESP-IDF v6.1.1 Mbed TLS 4.1.1 sources.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
MBED_TARGET="${MBED_TARGET:-riscv32}"
MBED_MCPU="${MBED_MCPU:-esp32s3}"
IDF_DIR="${IDF_PATH:-$HOME/esp/idf-v611}"
MBED_DIR="$IDF_DIR/components/mbedtls/mbedtls"
PSA_DIR="$MBED_DIR/tf-psa-crypto"
OUT_LIB="${MBED_OUT_DIR:-$SCRIPT_DIR/_lib}/libmbedtls_llgo.a"
STAMP="${MBED_OUT_DIR:-$SCRIPT_DIR/_lib}/.libmbedtls_llgo.stamp"
INC_OUT="$SCRIPT_DIR/_include"

CFG_HASH="$( (cat "$SCRIPT_DIR/mbedtls_config_llgo.h" "$SCRIPT_DIR/crypto_config_llgo.h") | shasum -a 256 | awk '{print "0x" substr($1,1,8) "u"}' )"
if [[ "${1:-}" != "--force" && -f "$OUT_LIB" && -f "$STAMP" && "$(cat "$STAMP")" == "$CFG_HASH" ]]; then
    echo "libmbedtls_llgo.a up to date (cfg=$CFG_HASH)"
    exit 0
fi

if [[ ! -d "$MBED_DIR/library" || ! -d "$PSA_DIR/core" ]]; then
    echo "ERROR: ESP-IDF v6.1.1 mbedtls not found at $MBED_DIR" >&2
    exit 1
fi

# Locate esp-clang & llvm-ar + riscv32 newlib include from llgo crosscompile cache
CLANG_DIR="$(ls -d "$HOME"/Library/Caches/llgo/crosscompile/esp-clang-* 2>/dev/null | grep -v '\.lock$' | sort | tail -1)"
NEWLIB_SRC="$(ls -d "$HOME"/Library/Caches/llgo/crosscompile/newlib-esp32-esp-* 2>/dev/null | grep -vE '(\.lock$|-llvm-)' | sort | tail -1)"
CLANG="$CLANG_DIR/bin/clang"
AR="$CLANG_DIR/bin/llvm-ar"
if [[ ! -x "$CLANG" || ! -x "$AR" || ! -d "$NEWLIB_SRC/newlib/libc/include" ]]; then
    echo "ERROR: llgo esp-clang / newlib-esp32 cache not found under ~/Library/Caches/llgo/crosscompile" >&2
    exit 1
fi

mkdir -p "${MBED_OUT_DIR:-$SCRIPT_DIR/_lib}" "$INC_OUT"
rm -rf "$INC_OUT"/*
cp -R "$MBED_DIR/include/mbedtls" "$INC_OUT/mbedtls"
cp -R "$PSA_DIR/include/psa" "$INC_OUT/psa"
cp -R "$PSA_DIR/include/mbedtls"/* "$INC_OUT/mbedtls/"
cp -R "$PSA_DIR/drivers/builtin/include/mbedtls"/* "$INC_OUT/mbedtls/"
cp -R "$PSA_DIR/include/tf-psa-crypto" "$INC_OUT/tf-psa-crypto"
cp "$SCRIPT_DIR/mbedtls_config_llgo.h" "$INC_OUT/mbedtls_config_llgo.h"
cp "$SCRIPT_DIR/crypto_config_llgo.h" "$INC_OUT/crypto_config_llgo.h"

TMPDIR_BUILD="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_BUILD"' EXIT

mkdir -p "$TMPDIR_BUILD/shim/mbedtls"
for hdr in "$PSA_DIR/drivers/builtin/include/mbedtls/private/"*.h; do
    base="$(basename "$hdr")"
    printf '#pragma once\n#include "mbedtls/private/%s"\n' "$base" > "$TMPDIR_BUILD/shim/mbedtls/$base"
done

if [[ "$MBED_TARGET" == xtensa ]]; then
    TARGET_FLAGS=(--target=xtensa -mcpu="$MBED_MCPU")
else
    TARGET_FLAGS=(--target=riscv32-esp-elf -march="${MBED_MARCH:-rv32imc_zicsr}" -mabi="${MBED_MABI:-ilp32}")
fi

CFLAGS=(
    "${TARGET_FLAGS[@]}"
    -Os
    -ffunction-sections
    -fdata-sections
    -fno-exceptions
    -std=c99
    -Wno-unused-function
    -Wno-unused-parameter
    -isystem "$NEWLIB_SRC/newlib/libc/include"
    -I"$TMPDIR_BUILD/shim"
    -I"$INC_OUT"
    -I"$MBED_DIR/library"
    -I"$PSA_DIR/core"
    -I"$PSA_DIR/dispatch"
    -I"$PSA_DIR/drivers/builtin/include"
    -I"$PSA_DIR/drivers/builtin/src"
    -I"$PSA_DIR/drivers/everest/include"
    -I"$PSA_DIR/drivers/p256-m"
    -I"$PSA_DIR/extras"
    -I"$PSA_DIR/platform"
    -I"$PSA_DIR/utilities"
    '-DMBEDTLS_CONFIG_FILE="mbedtls_config_llgo.h"'
    '-DTF_PSA_CRYPTO_CONFIG_FILE="crypto_config_llgo.h"'
)

# Emit config hash guard symbol
cat > "$TMPDIR_BUILD/cfg_hash.c" <<EOF
#include <stdint.h>
const uint32_t llgo_mbedtls_cfg_hash = ${CFG_HASH};
EOF

SRCS=(
    "$TMPDIR_BUILD/cfg_hash.c"
    # Mbed TLS 4.1.1 core TLS 1.2 + TLS 1.3 client + X.509
    "$MBED_DIR/library/mbedtls_config.c"
    "$MBED_DIR/library/mps_reader.c"
    "$MBED_DIR/library/mps_trace.c"
    "$MBED_DIR/library/ssl_ciphersuites.c"
    "$MBED_DIR/library/ssl_client.c"
    "$MBED_DIR/library/ssl_msg.c"
    "$MBED_DIR/library/ssl_tls.c"
    "$MBED_DIR/library/ssl_tls12_client.c"
    "$MBED_DIR/library/ssl_tls13_client.c"
    "$MBED_DIR/library/ssl_tls13_generic.c"
    "$MBED_DIR/library/ssl_tls13_keys.c"
    "$MBED_DIR/library/version.c"
    "$MBED_DIR/library/x509.c"
    "$MBED_DIR/library/x509_crt.c"
    "$MBED_DIR/library/x509_oid.c"
    # TF-PSA-Crypto core
    "$PSA_DIR/core/psa_crypto.c"
    "$PSA_DIR/core/psa_crypto_client.c"
    "$PSA_DIR/core/psa_crypto_driver_wrappers_no_static.c"
    "$PSA_DIR/core/psa_crypto_random.c"
    "$PSA_DIR/core/psa_crypto_slot_management.c"
    "$PSA_DIR/core/psa_util.c"
    "$PSA_DIR/core/tf_psa_crypto_config.c"
    "$PSA_DIR/core/tf_psa_crypto_version.c"
    # TF-PSA-Crypto built-in software drivers
    "$PSA_DIR/drivers/builtin/src/aes.c"
    "$PSA_DIR/drivers/builtin/src/bignum.c"
    "$PSA_DIR/drivers/builtin/src/bignum_core.c"
    "$PSA_DIR/drivers/builtin/src/bignum_mod.c"
    "$PSA_DIR/drivers/builtin/src/bignum_mod_raw.c"
    "$PSA_DIR/drivers/builtin/src/block_cipher.c"
    "$PSA_DIR/drivers/builtin/src/chacha20.c"
    "$PSA_DIR/drivers/builtin/src/chachapoly.c"
    "$PSA_DIR/drivers/builtin/src/cipher.c"
    "$PSA_DIR/drivers/builtin/src/cipher_wrap.c"
    "$PSA_DIR/drivers/builtin/src/ecdsa.c"
    "$PSA_DIR/drivers/builtin/src/ecp.c"
    "$PSA_DIR/drivers/builtin/src/ecp_curves.c"
    "$PSA_DIR/drivers/builtin/src/ecp_curves_new.c"
    "$PSA_DIR/drivers/builtin/src/gcm.c"
    "$PSA_DIR/drivers/builtin/src/hmac_drbg.c"
    "$PSA_DIR/drivers/builtin/src/poly1305.c"
    "$PSA_DIR/drivers/builtin/src/psa_crypto_aead.c"
    "$PSA_DIR/drivers/builtin/src/psa_crypto_cipher.c"
    "$PSA_DIR/drivers/builtin/src/psa_crypto_ecp.c"
    "$PSA_DIR/drivers/builtin/src/psa_crypto_hash.c"
    "$PSA_DIR/drivers/builtin/src/psa_crypto_mac.c"
    "$PSA_DIR/drivers/builtin/src/psa_crypto_rsa.c"
    "$PSA_DIR/drivers/builtin/src/psa_util_internal.c"
    "$PSA_DIR/drivers/builtin/src/rsa.c"
    "$PSA_DIR/drivers/builtin/src/rsa_alt_helpers.c"
    "$PSA_DIR/drivers/builtin/src/sha1.c"
    "$PSA_DIR/drivers/builtin/src/sha256.c"
    "$PSA_DIR/drivers/builtin/src/sha512.c"
    # TF-PSA-Crypto extras, platform & utilities
    "$PSA_DIR/extras/md.c"
    "$PSA_DIR/extras/pk.c"
    "$PSA_DIR/extras/pk_ecc.c"
    "$PSA_DIR/extras/pk_rsa.c"
    "$PSA_DIR/extras/pk_wrap.c"
    "$PSA_DIR/extras/pkparse.c"
    "$PSA_DIR/platform/platform.c"
    "$PSA_DIR/platform/platform_util.c"
    "$PSA_DIR/utilities/asn1parse.c"
    "$PSA_DIR/utilities/asn1write.c"
    "$PSA_DIR/utilities/base64.c"
    "$PSA_DIR/utilities/constant_time.c"
    "$PSA_DIR/utilities/oid.c"
    "$PSA_DIR/utilities/pem.c"
)

echo "Compiling ${#SRCS[@]} Mbed TLS 4.1.1 sources (RV32IMC, cfg=$CFG_HASH)..."
IDX=0
OBJS=()
JOBS=8
PIDS=()
for src in "${SRCS[@]}"; do
    base="$(basename "$src" .c)"
    obj="$TMPDIR_BUILD/${IDX}_${base}.o"
    OBJS+=("$obj")
    "$CLANG" "${CFLAGS[@]}" -c "$src" -o "$obj" &
    PIDS+=($!)
    IDX=$((IDX + 1))
    if (( ${#PIDS[@]} >= JOBS )); then
        for pid in "${PIDS[@]}"; do
            wait "$pid"
        done
        PIDS=()
    fi
done
for pid in "${PIDS[@]}"; do
    wait "$pid"
done

rm -f "$OUT_LIB"
"$AR" rcs "$OUT_LIB" "${OBJS[@]}"
echo "$CFG_HASH" > "$STAMP"
(cd "$SCRIPT_DIR" && for f in mbedtls_config_llgo.h crypto_config_llgo.h _lib/libmbedtls_llgo.a _lib-f/libmbedtls_llgo.a _lib-s3/libmbedtls_llgo.a; do
    [[ -f "$f" ]] && shasum -a 256 "$f"
done > MANIFEST.sha256)
ls -lh "$OUT_LIB"
echo "Built $OUT_LIB (cfg=$CFG_HASH)"

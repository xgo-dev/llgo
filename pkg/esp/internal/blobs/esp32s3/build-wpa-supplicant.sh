#!/usr/bin/env bash
# Build libwpa_supplicant.a and libregulatory.a for ESP32-S3 from the
# ESP-IDF v6.1.1 source tree, and capture the sdkconfig.h of the same
# configuration so the C glue compiles against the blob's exact option set.
#
# The supplicant is built with its internal crypto: mbedtls crypto and SHA
# are disabled so CONFIG_CRYPTO_INTERNAL is defined (the mbedtls-PSA variant
# needs libmbedcrypto, which this baremetal tree does not link). SAE/OWE are
# disabled for the same reason.
#
# Usage: IDF_PATH=~/esp/idf-v611 bash ./build-wpa-supplicant.sh
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/idf-v611}"
CACHE="$(ls -d "$HOME"/Library/Caches/llgo/crosscompile/esp-clang-* 2>/dev/null | grep -v '\.lock$' | sort | tail -1)"
LLVM_AR="${LLVM_AR:-$CACHE/bin/llvm-ar}"
LLVM_OBJCOPY="${LLVM_OBJCOPY:-$CACHE/bin/llvm-objcopy}"

if [ ! -d "$IDF_PATH/examples/wifi/scan" ]; then
    echo "error: IDF_PATH=$IDF_PATH has no examples/wifi/scan" >&2
    exit 1
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

cp -R "$IDF_PATH/examples/wifi/scan" "$WORK/scan"
rm -rf "$WORK/scan/build" "$WORK/scan/sdkconfig" "$WORK/scan/sdkconfig.old"

(
    source "$IDF_PATH/export.sh" >/dev/null 2>&1
    cd "$WORK/scan"
    idf.py set-target esp32s3 >/dev/null
    python3 - <<'EOF'
p = 'sdkconfig'
t = open(p).read()
for k in ['ESP_WIFI_ENABLE_WPA3_SAE', 'ESP_WIFI_ENABLE_SAE_H2E', 'ESP_WIFI_ENABLE_SAE_PK',
          'ESP_WIFI_ENABLE_WPA3_OWE_STA', 'ESP_WIFI_ENABLE_WPA3_OWE_SOFTAP',
          'ESP_WIFI_MBEDTLS_CRYPTO', 'ESP_WIFI_MBEDTLS_TLS_CLIENT',
          'MBEDTLS_SHA1_C', 'MBEDTLS_HARDWARE_SHA']:
    t = t.replace('CONFIG_%s=y' % k, '# CONFIG_%s is not set' % k)
open(p, 'w').write(t)
EOF
    idf.py reconfigure >/dev/null
    ninja -C build esp-idf/wpa_supplicant/libwpa_supplicant.a >/dev/null
)

# ---- libwpa_supplicant.a: strip debug + xtensa metadata sections ----
strip_xtensa_obj() {
    local obj="$1"
    "$LLVM_OBJCOPY" --strip-debug --remove-section=.xtensa.info --remove-section=.xt.prop \
        --remove-section=.xt.lit --remove-section=.comment "$obj" 2>/dev/null || true
}

mkdir -p "$WORK/obj"
(cd "$WORK/obj" && "$LLVM_AR" x "$WORK/scan/build/esp-idf/wpa_supplicant/libwpa_supplicant.a")
python3 "$DIR/fix-pool-relocs.py" "$WORK"/obj/*.obj
python3 "$DIR/strip-relax-relocs.py" "$WORK"/obj/*.obj
for o in "$WORK/obj"/*.obj; do
    strip_xtensa_obj "$o"
done

mkdir -p "$DIR/_lib"
rm -f "$DIR/_lib/libwpa_supplicant.a"
"$LLVM_AR" rcs "$DIR/_lib/libwpa_supplicant.a" "$WORK/obj"/*.obj
echo "wrote $DIR/_lib/libwpa_supplicant.a ($(ls "$WORK/obj"/*.obj | wc -l | tr -d ' ') objects)"

# ---- libregulatory.a: single-object archive from libesp_wifi.a ----
mkdir -p "$WORK/reg"
REG_MEMBER="$("$LLVM_AR" t "$WORK/scan/build/esp-idf/esp_wifi/libesp_wifi.a" | grep -i regulatory | head -1)"
(cd "$WORK/reg" && "$LLVM_AR" x "$WORK/scan/build/esp-idf/esp_wifi/libesp_wifi.a" "$REG_MEMBER")
REG_OBJ="$WORK/reg/$REG_MEMBER"
python3 "$DIR/fix-pool-relocs.py" "$REG_OBJ"
python3 "$DIR/strip-relax-relocs.py" "$REG_OBJ"
strip_xtensa_obj "$REG_OBJ"
rm -f "$DIR/_lib/libregulatory.a"
"$LLVM_AR" rcs "$DIR/_lib/libregulatory.a" "$REG_OBJ"
echo "wrote $DIR/_lib/libregulatory.a ($REG_MEMBER)"

# ---- sdkconfig.h of this exact configuration ----
cp "$WORK/scan/build/config/sdkconfig.h" "$DIR/_include/sdkconfig.h"
echo "wrote $DIR/_include/sdkconfig.h"

#!/usr/bin/env bash
# Build libwpa_supplicant.a for ESP32-S31 from the ESP-IDF v6.1.1 tree.
#
# The S31 libnet80211 blob (v6.1.1) calls the supplicant's hostap_sta_join
# through the v6.1.1 one-argument ABI (a pointer to the join-params struct).
# The C3 and S31 libnet80211 blobs are built from IDF v6.1.1 and call
# hostap_sta_join through the one-argument ABI (a pointer to the join-params
# struct). Build each chip's supplicant from the same tree rather than reusing
# an archive from another chip or an older IDF, or the AP station-join path
# faults in cnx_node_search.
#
# The supplicant is built with its internal crypto: mbedtls crypto and SHA
# are disabled so CONFIG_CRYPTO_INTERNAL is defined (the mbedtls-PSA variant
# needs libmbedcrypto, which this baremetal tree does not link).
#
# Usage: IDF_PATH=~/esp/idf-v611 bash ./build-wpa-supplicant.sh
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/idf-v611}"
LLVM_AR="${LLVM_AR:-$(command -v llvm-ar || echo /opt/homebrew/opt/llvm/bin/llvm-ar)}"
LLVM_OBJCOPY="${LLVM_OBJCOPY:-$(command -v llvm-objcopy || echo /opt/homebrew/opt/llvm/bin/llvm-objcopy)}"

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
    idf.py set-target esp32s31 >/dev/null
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
    ninja -C build esp-idf/wpa_supplicant/libwpa_supplicant.a
)

mkdir -p "$WORK/obj"
(cd "$WORK/obj" && "$LLVM_AR" x "$WORK/scan/build/esp-idf/wpa_supplicant/libwpa_supplicant.a")
for o in "$WORK/obj"/*.obj; do
    "$LLVM_OBJCOPY" --strip-debug --remove-section=.riscv.attributes "$o" 2>/dev/null || true
done

mkdir -p "$DIR/_lib"
rm -f "$DIR/_lib/libwpa_supplicant.a"
"$LLVM_AR" rcs "$DIR/_lib/libwpa_supplicant.a" "$WORK/obj"/*.obj
echo "wrote $DIR/_lib/libwpa_supplicant.a ($(ls "$WORK/obj"/*.obj | wc -l | tr -d ' ') objects)"

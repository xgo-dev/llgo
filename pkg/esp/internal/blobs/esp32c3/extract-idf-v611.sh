#!/usr/bin/env bash
# Extract ESP32-C3 WiFi/PHY/Coex/BT blobs, headers, and ROM ld scripts
# pinned to the stable ESP-IDF v6.1.1 release tag from $IDF_PATH.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/esp-idf}"
IDF_TAG="${IDF_TAG:-v6.1.1}"

if [ ! -d "$IDF_PATH/.git" ]; then
  echo "error: IDF_PATH ($IDF_PATH) is not an esp-idf git repo" >&2
  exit 1
fi

sub_sha() {
  git -C "$IDF_PATH" ls-tree "$IDF_TAG" "$1" | awk '{print $3}'
}

WIFI_SHA="$(sub_sha components/esp_wifi/lib)"
PHY_SHA="$(sub_sha components/esp_phy/lib)"
COEX_SHA="$(sub_sha components/esp_coex/lib)"
BT_SHA="$(sub_sha components/bt/controller/lib_esp32c3_family)"

RAW_LIB="$(mktemp -d)"
trap 'rm -rf "$RAW_LIB"' EXIT

mkdir -p "$DIR/_lib" "$DIR/_rom" "$DIR/_include/esp_private" "$DIR/_include/local"

for lib in core espnow mesh net80211 pp smartconfig wapi; do
  git -C "$IDF_PATH/components/esp_wifi/lib" show "${WIFI_SHA}:esp32c3/lib${lib}.a" > "$RAW_LIB/lib${lib}.a"
done
git -C "$IDF_PATH/components/esp_phy/lib" show "${PHY_SHA}:esp32c3/libphy.a" > "$RAW_LIB/libphy.a"
git -C "$IDF_PATH/components/esp_phy/lib" show "${PHY_SHA}:esp32c3/libbtbb.a" > "$RAW_LIB/libbtbb.a"
git -C "$IDF_PATH/components/esp_coex/lib" show "${COEX_SHA}:esp32c3/libcoexist.a" > "$RAW_LIB/libcoexist.a"
git -C "$IDF_PATH/components/bt/controller/lib_esp32c3_family" show "${BT_SHA}:esp32c3/libbtdm_app_flash.a" > "$RAW_LIB/libbtdm_app_flash.a"

for f in esp32c3.rom.ld esp32c3.rom.api.ld esp32c3.rom.libgcc.ld \
         esp32c3.rom.version.ld esp32c3.rom.eco3.ld \
         esp32c3.rom.bt_funcs.ld esp32c3.rom.eco3_bt_funcs.ld; do
  git -C "$IDF_PATH" show "$IDF_TAG:components/esp_rom/esp32c3/ld/$f" > "$DIR/_rom/$f"
done

git -C "$IDF_PATH" show "$IDF_TAG:components/bt/include/esp32c3/include/esp_bt.h" > "$DIR/_include/esp_bt.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_wifi.h" > "$DIR/_include/esp_wifi.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_now.h" > "$DIR/_include/esp_now.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_wifi_types_generic.h" > "$DIR/_include/esp_wifi_types_generic.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/local/esp_wifi_types_native.h" > "$DIR/_include/local/esp_wifi_types_native.h"
cp "$DIR/_include/local/esp_wifi_types_native.h" "$DIR/_include/esp_wifi_types_native.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_wifi_crypto_types.h" > "$DIR/_include/esp_wifi_crypto_types.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_private/wifi_os_adapter.h" > "$DIR/_include/esp_private/wifi_os_adapter.h"

echo "Extracted ESP-IDF $IDF_TAG (wifi=$WIFI_SHA phy=$PHY_SHA coex=$COEX_SHA bt=$BT_SHA)"
SRC_DIR="$RAW_LIB" DST_DIR="$DIR/_lib" "$DIR/normalize-blobs.sh"
(cd "$DIR/_lib" && shasum -a 256 *.a | sort -k2) > "$DIR/MANIFEST.sha256"
echo "Wrote $DIR/MANIFEST.sha256"

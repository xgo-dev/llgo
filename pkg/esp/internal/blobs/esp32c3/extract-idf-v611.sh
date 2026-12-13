#!/usr/bin/env bash
# Extract ESP32-C3 WiFi/PHY/Coex blobs, WiFi v9 headers, and ROM ld scripts
# pinned to the stable ESP-IDF v6.1.1 release tag from $IDF_PATH.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/esp-idf}"
IDF_TAG="${IDF_TAG:-v6.1.1}"
PARTS="$DIR/idfparts"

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

mkdir -p "$PARTS/lib" "$PARTS/rom" "$PARTS/include-all/esp_private"

for lib in core espnow mesh net80211 pp smartconfig wapi; do
  git -C "$IDF_PATH/components/esp_wifi/lib" show "${WIFI_SHA}:esp32c3/lib${lib}.a" > "$PARTS/lib/lib${lib}.a"
done
git -C "$IDF_PATH/components/esp_phy/lib" show "${PHY_SHA}:esp32c3/libphy.a" > "$PARTS/lib/libphy.a"
git -C "$IDF_PATH/components/esp_phy/lib" show "${PHY_SHA}:esp32c3/libbtbb.a" > "$PARTS/lib/libbtbb.a"
git -C "$IDF_PATH/components/esp_coex/lib" show "${COEX_SHA}:esp32c3/libcoexist.a" > "$PARTS/lib/libcoexist.a"
git -C "$IDF_PATH/components/bt/controller/lib_esp32c3_family" show "${BT_SHA}:esp32c3/libbtdm_app_flash.a" > "$PARTS/lib/libbtdm_app_flash.a"

for f in esp32c3.rom.ld esp32c3.rom.api.ld esp32c3.rom.libgcc.ld \
         esp32c3.rom.version.ld esp32c3.rom.eco3.ld \
         esp32c3.rom.bt_funcs.ld esp32c3.rom.eco3_bt_funcs.ld; do
  git -C "$IDF_PATH" show "$IDF_TAG:components/esp_rom/esp32c3/ld/$f" > "$PARTS/rom/$f"
done

git -C "$IDF_PATH" show "$IDF_TAG:components/bt/include/esp32c3/include/esp_bt.h" > "$PARTS/include-all/esp_bt.h"

git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_wifi.h" > "$PARTS/include-all/esp_wifi.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_now.h" > "$PARTS/include-all/esp_now.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_wifi_types_generic.h" > "$PARTS/include-all/esp_wifi_types_generic.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_wifi_crypto_types.h" > "$PARTS/include-all/esp_wifi_crypto_types.h"
git -C "$IDF_PATH" show "$IDF_TAG:components/esp_wifi/include/esp_private/wifi_os_adapter.h" > "$PARTS/include-all/esp_private/wifi_os_adapter.h"

echo "Extracted ESP-IDF $IDF_TAG (wifi=$WIFI_SHA phy=$PHY_SHA coex=$COEX_SHA)"
"$DIR/normalize-blobs.sh"
(cd "$PARTS/lib" && shasum -a 256 *.a) > "$PARTS/MANIFEST.sha256"
echo "Wrote $PARTS/MANIFEST.sha256"

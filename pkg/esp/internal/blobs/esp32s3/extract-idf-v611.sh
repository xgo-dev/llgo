#!/usr/bin/env bash
# Extract the ESP32-S3 WiFi/PHY/Coex prebuilt blobs and ROM linker scripts
# pinned to the ESP-IDF v6.1.1 release tag, then normalize them for lld.
#
# IDF_PATH must point at an esp-idf git checkout that has the v6.1.1 tag and
# the matching esp_wifi/lib, esp_phy/lib and esp_coex/lib submodule commits.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/esp-idf}"
IDF_TAG="${IDF_TAG:-v6.1.1}"

if [ ! -e "$IDF_PATH/.git" ]; then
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

mkdir -p "$DIR/_lib" "$DIR/_rom"

for lib in core espnow mesh net80211 pp smartconfig wapi; do
    git -C "$IDF_PATH/components/esp_wifi/lib" show \
        "${WIFI_SHA}:esp32s3/lib${lib}.a" > "$DIR/_lib/lib${lib}.a"
done
git -C "$IDF_PATH/components/esp_phy/lib" show \
    "${PHY_SHA}:esp32s3/libphy.a" > "$DIR/_lib/libphy.a"
git -C "$IDF_PATH/components/esp_phy/lib" show \
    "${PHY_SHA}:esp32s3/libbtbb.a" > "$DIR/_lib/libbtbb.a"
git -C "$IDF_PATH/components/esp_coex/lib" show \
    "${COEX_SHA}:esp32s3/libcoexist.a" > "$DIR/_lib/libcoexist.a"
git -C "$IDF_PATH/components/bt/controller/lib_esp32c3_family" show \
    "${BT_SHA}:esp32s3/libbtdm_app_flash.a" > "$DIR/_lib/libbtdm_app_flash.a"

for f in esp32s3.rom.ld esp32s3.rom.api.ld esp32s3.rom.libgcc.ld \
         esp32s3.rom.version.ld; do
    git -C "$IDF_PATH" show "$IDF_TAG:components/esp_rom/esp32s3/ld/$f" \
        > "$DIR/_rom/$f"
done

echo "Extracted ESP-IDF $IDF_TAG (wifi=$WIFI_SHA phy=$PHY_SHA coex=$COEX_SHA bt=$BT_SHA)"
bash "$DIR/normalize-blobs.sh"
(cd "$DIR/_lib" && shasum -a 256 *.a | sort -k2) > "$DIR/MANIFEST.sha256"
echo "Wrote $DIR/MANIFEST.sha256"

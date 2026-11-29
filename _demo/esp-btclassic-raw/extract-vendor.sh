#!/usr/bin/env bash
# Rebuild vendor/ (the pinned IDF BT source trees, classic flavor) from the
# espressif/idf docker image. Same discipline as ../esp-bt-raw/extract-vendor.sh:
# the image is pinned in btparts/lib/MANIFEST.sha256's header and
# vendor/MANIFEST.sha256 records every vendored file's sha256.
#
# Classic-only tree: Bluedroid host (host/bluedroid) + the shared btc core and
# osi layers (common/btc, common/osi, common/osal, log shims) + the controller
# wrapper and porting_btdm transport. No NimBLE, no ble_profiles.
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
IMG="${IDF_IMAGE:-espressif/idf:latest}"
rm -rf "$DIR/vendor"
mkdir -p "$DIR/vendor/components/bt"
docker run --rm -v "$DIR/vendor:/out" --entrypoint bash "$IMG" -c '
set -e
cd /opt/esp/idf/components/bt
dest=/out/components/bt
mkdir -p $dest/include $dest/controller/esp32s31 $dest/common $dest/porting_btdm $dest/porting $dest/host
cp -r include/common $dest/include/
cp -r include/esp32s31/include $dest/include/esp32s31_include.tmp && mkdir -p $dest/include/esp32s31 && mv $dest/include/esp32s31_include.tmp $dest/include/esp32s31/include
cp controller/esp32s31/bt.c controller/esp32s31/btdm_broker.c $dest/controller/esp32s31/
# shared host-side layers the classic build compiles
cp -r common/osi $dest/common/
cp -r common/btc $dest/common/
cp -r common/osal $dest/common/
cp -r common/hci_log $dest/common/
cp -r common/ble_log $dest/common/
cp -r common/include $dest/common/
cp -r common/api $dest/common/
cp -r common/tinycrypt $dest/common/
# controller porting (btdm_common + bredr include/headers; ble/ headers only,
# no ble/ sources compile in the classic build)
mkdir -p $dest/porting_btdm/controller
cp -r porting_btdm/controller/btdm_common $dest/porting_btdm/controller/
mkdir -p $dest/porting_btdm/controller/bredr
cp -r porting_btdm/controller/bredr/include $dest/porting_btdm/controller/bredr/
mkdir -p $dest/porting_btdm/controller/bredr/src
cp porting_btdm/controller/bredr/src/bredr.c porting_btdm/controller/bredr/src/bredr_mempool.c $dest/porting_btdm/controller/bredr/src/
cp -r porting_btdm/transport $dest/porting_btdm/
cp -r porting/include $dest/porting/
# Bluedroid host: source of truth, no pruning (the sdkconfig gates decide
# what each file compiles to, exactly like the reference IDF build)
cp -r host/bluedroid $dest/host/
rm -rf $dest/host/bluedroid/external/sbc
rm -rf $dest/common/tinycrypt/test
rm -rf $dest/common/btc/profile/esp/blufi/profiles
rm -rf $dest/common/osi/test 2>/dev/null || true
'
find "$DIR/vendor" -type f -name "*.c" -o -type f -name "*.h" | sort | xargs shasum -a 256 > "$DIR/vendor/MANIFEST.sha256"
echo "vendor rebuilt: $(wc -l < "$DIR/vendor/MANIFEST.sha256") files"

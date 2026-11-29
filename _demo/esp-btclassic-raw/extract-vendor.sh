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
# controller porting (btdm_common + ble/bredr includes; ble/src sources do
# not compile in the classic build but their headers are on the include
# closure - btdm_le.h includes ble_user_cfg.h unconditionally)
mkdir -p $dest/porting_btdm/controller
cp -r porting_btdm/controller/btdm_common $dest/porting_btdm/controller/
cp -r porting_btdm/controller/ble/include $dest/porting_btdm/controller/ble_include.tmp && mkdir -p $dest/porting_btdm/controller/ble && mv $dest/porting_btdm/controller/ble_include.tmp $dest/porting_btdm/controller/ble/include
mkdir -p $dest/porting_btdm/controller/bredr
cp -r porting_btdm/controller/bredr/include $dest/porting_btdm/controller/bredr/
mkdir -p $dest/porting_btdm/controller/bredr/src
cp porting_btdm/controller/bredr/src/bredr.c porting_btdm/controller/bredr/src/bredr_mempool.c $dest/porting_btdm/controller/bredr/src/
cp -r porting_btdm/transport $dest/porting_btdm/
cp -r porting/include $dest/porting/
# Bluedroid host: source of truth, no pruning (the sdkconfig gates decide
# what each file compiles to, exactly like the reference IDF build)
mkdir -p $dest/ble_profiles/common/include
cp ble_profiles/common/include/bt_prf_task.h $dest/ble_profiles/common/include/
cp -r /opt/esp/idf/components/heap/tlsf /out/components/tlsf
cp -r host/bluedroid $dest/host/
rm -rf $dest/host/bluedroid/external/sbc
rm -rf $dest/common/tinycrypt/test
rm -rf $dest/common/btc/profile/esp/blufi/profiles
rm -rf $dest/common/osi/test 2>/dev/null || true
'
find "$DIR/vendor" -type f -name "*.c" -o -type f -name "*.h" | sort | xargs shasum -a 256 > "$DIR/vendor/MANIFEST.sha256"
echo "vendor rebuilt: $(wc -l < "$DIR/vendor/MANIFEST.sha256") files"

# vendor/chip: the modem-clock/btbb/ecc sources the build compiles (the
# esp_hw_support/hal/esp_phy files the BLE demo also carries; the esp32s31
# port files only)
docker run --rm -v "$DIR/vendor:/out" --entrypoint bash "$IMG" -c '
set -e
C=/opt/esp/idf/components
mkdir -p /out/chip/hal /out/chip/modem
cp $C/esp_hw_support/modem/modem_clock.c /out/chip/
cp $C/esp_hw_support/modem/port/esp32s31/modem_clock_impl.c /out/chip/
cp $C/hal/esp32s31/modem_clock_hal.c /out/chip/
cp $C/esp_hal_security/ecc_hal.c /out/chip/
cp $C/esp_phy/src/btbb_init.c /out/chip/
cp $C/esp_hal_clock/esp32s31/include/hal/modem_clock_ll.h /out/chip/hal/
cp $C/hal/include/hal/modem_clock_types.h /out/chip/hal/
cp $C/hal/include/hal/modem_clock_hal.h /out/chip/hal/
cp $C/hal/esp32s31/include/hal/modem_syscon_ll.h /out/chip/hal/
cp $C/hal/esp32s31/include/hal/modem_lpcon_ll.h /out/chip/hal/
cp $C/esp_hw_support/modem/include/modem/modem_clock_impl.h /out/chip/modem/
cp $C/esp_hw_support/include/esp_private/esp_modem_clock.h /out/chip/modem/
'
find "$DIR/vendor/chip" -type f | sort | xargs shasum -a 256 > "$DIR/vendor/chip/MANIFEST.sha256"
echo "chip sources: $(ls "$DIR/vendor/chip"/*.c | wc -l | tr -d ' ') c files"

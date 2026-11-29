#!/usr/bin/env bash
# Rebuild btparts/chips (the esp32s31 chip headers the BT build includes)
# from the pinned espressif/idf docker image, then trim to the set the build
# actually used (recorded in chips/MANIFEST.sha256 by trim-chips.sh).
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
IMG="${IDF_IMAGE:-espressif/idf:latest}"
OUT="$DIR/btparts/chips"
rm -rf "$OUT"
mkdir -p "$OUT/hal" "$OUT/soc" "$OUT/modem" "$OUT/rom" "$OUT/esp_private"
docker run --rm -v "$OUT:/out" --entrypoint bash "$IMG" -c '
set -e
C=/opt/esp/idf/components
cp $C/soc/esp32s31/register/soc/*.h /out/soc/
cp $C/soc/esp32s31/include/soc/*.h /out/soc/
cp -r $C/soc/esp32s31/include/modem /out/modemdir && cp /out/modemdir/*.h /out/modem/ && rm -rf /out/modemdir
cp $C/esp_rom/esp32s31/include/esp32s31/rom/*.h /out/rom/
cp $C/hal/esp32s31/include/hal/*.h /out/hal/
cp $C/esp_hal_clock/esp32s31/include/hal/*.h /out/hal/
cp $C/esp_hal_security/esp32s31/include/hal/*.h /out/hal/
cp $C/esp_hal_regi2c/esp32s31/include/hal/*.h /out/hal/
cp $C/hal/include/hal/modem_clock_hal.h /out/hal/
cp $C/soc/esp32s31/include/periph_defs.h /out/
cp $C/esp_system/include/esp_task.h /out/
cp $C/esp_common/include/esp_macros.h /out/
cp $C/esp_hw_support/include/esp_clk_tree.h /out/
cp $C/esp_hw_support/include/esp_private/esp_modem_clock.h $C/esp_hw_support/include/esp_private/esp_clk_tree_common.h $C/esp_hw_support/include/esp_private/esp_pau.h $C/esp_hw_support/include/esp_private/periph_ctrl.h /out/esp_private/
cp $C/esp_security/include/esp_crypto_lock.h $C/esp_security/include/esp_crypto_periph_clk.h /out/
rm -rf /out/hal/axi_icm_ll.h /out/hal/cpu_utility_ll.h /out/hal/crosscore_int_ll.h /out/hal/lp_*.h 2>/dev/null || true
'
echo "chips extracted: $(find "$OUT" -name '*.h' | wc -l | tr -d ' ') headers"
echo "trim with: build, then run trim-chips.sh against the used set"

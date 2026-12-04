#!/usr/bin/env bash
# Pull the vendored ESP32-C3 parts from the pinned ESP-IDF checkout and
# normalize the closed-source blob archives for the llgo link.
#
# Pinned source: ESP-IDF master commit ad20ded62a2 (v6.3-dev), the same
# vintage the esp-wifi-raw (S31) demo pins - see idfparts/MANIFEST.md for
# the per-file sha256. IDF_PATH must point at that checkout; the WiFi blob
# archives and ROM linker scripts come straight from it, so the same commit
# reproduces every byte.
#
# Layout written:
#   idfparts/lib/            the 9 blob archives (gitignored)
#   idfparts/rom/            10 non-Bluetooth ROM linker scripts (gitignored)
#   idfparts/include*/       header trees (tracked; include-all is the flat
#                            -I the OSAL C compiles against)
#   idfparts/sdkconfig.h / bootloader.bin / partition-table.bin (gitignored,
#                            refreshed from an esp32c3 IDF control build via
#                            SDKCONFIG_H / C3_BOOTLOADER / C3_PARTTABLE)
#
# The include tree is chip-generic for this IDF commit (verified: no
# esp32s31-specific header under it), tracked in git, refreshed only when
# missing. normalize-blobs.sh runs at the end to produce lib-soft/.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
PARTS="$DIR/idfparts"
IDF="${IDF_PATH:-$HOME/esp/esp-idf}"

if [ ! -d "$IDF/components/esp_wifi/lib/esp32c3" ]; then
    echo "error: $IDF is not an ESP-IDF checkout with esp32c3 blobs" >&2
    exit 1
fi

mkdir -p "$PARTS/lib" "$PARTS/rom"

for lib in core espnow mesh net80211 pp smartconfig wapi; do
    cp "$IDF/components/esp_wifi/lib/esp32c3/lib$lib.a" "$PARTS/lib/"
done
cp "$IDF/components/esp_phy/lib/esp32c3/libphy.a" "$PARTS/lib/"
cp "$IDF/components/esp_coex/lib/esp32c3/libcoexist.a" "$PARTS/lib/"

for f in esp32c3.rom.ld esp32c3.rom.api.ld esp32c3.rom.libc.ld \
         esp32c3.rom.libgcc.ld esp32c3.rom.newlib.ld esp32c3.rom.newlib-nano.ld \
         esp32c3.rom.newlib-time.ld esp32c3.rom.version.ld \
         esp32c3.rom.eco3.ld esp32c3.rom.eco7.ld; do
    cp "$IDF/components/esp_rom/esp32c3/ld/$f" "$PARTS/rom/"
done

# sdkconfig.h: the scan-example esp32c3 defaults (the control build this
# demo's bring-up was validated against; CONFIG_ESP_COEX_ENABLED=y, which
# the C3 blob requires - it references the coexist funcs unconditionally).
if [ -n "${SDKCONFIG_H:-}" ]; then
    cp "$SDKCONFIG_H" "$PARTS/sdkconfig.h"
    cp "$SDKCONFIG_H" "$PARTS/include-all/sdkconfig.h"
else
    echo "note: set SDKCONFIG_H to an esp32c3 build's config/sdkconfig.h to" \
         "refresh idfparts/sdkconfig.h (keeping the current pinned copy)" >&2
fi

# Bootloader + partition table: harvested from the pinned-IDF control build
# (idf.py -B build set-target esp32c3 && idf.py -B build build of
# examples/wifi/scan). merge order: bootloader @0x0 (the C3 ROM jumps to
# flash offset 0), table @0x8000, app @0x10000.
if [ -n "${C3_BOOTLOADER:-}" ]; then cp "$C3_BOOTLOADER" "$PARTS/bootloader.bin"; fi
if [ -n "${C3_PARTTABLE:-}" ]; then cp "$C3_PARTTABLE" "$PARTS/partition-table.bin"; fi
if [ ! -f "$PARTS/bootloader.bin" ] || [ ! -f "$PARTS/partition-table.bin" ]; then
    echo "note: set C3_BOOTLOADER / C3_PARTTABLE to refresh the flash parts" \
         "(keeping the current pinned copies)" >&2
fi

# Refresh the include trees only when missing (chip-generic headers).
if [ ! -f "$PARTS/include/shim/esp_wifi.h" ]; then
    echo "error: idfparts/include/ missing; restore it from git (tracked)" >&2
    exit 1
fi

"$DIR/normalize-blobs.sh"
echo "pull-parts: done"

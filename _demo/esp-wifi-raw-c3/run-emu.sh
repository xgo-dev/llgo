#!/usr/bin/env bash
# Run the C3 wifi firmware under esp-emu: merge the pinned bootloader and
# partition table (idfparts/, harvested from the pinned-IDF esp32c3 control
# build) with the app image at the C3 flash offsets, then boot.
#
# C3 merge offsets (differ from the S31 demo): the bootloader sits at 0x0
# (the C3 ROM jumps there), partition table at 0x8000, app at 0x10000.
#
# LOCKING: the CALLER must hold /tmp/esp-emu.lock (mkdir) around the whole
# invocation - this script does not take or release the lock itself, it
# only runs the emulator inside it.
#
# The application drives USB-Serial/JTAG (the esp32c3-flash device path),
# so --console usb-jtag is required or every print is swallowed.
set -uo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
EMU="${ESP_EMU:-$HOME/.local/bin/esp-emu}"
LOG="${1:-$DIR/emu-run.log}"

python3 - "$DIR" <<'PYEOF'
import sys, os
d = sys.argv[1]
flash = bytearray(b'\xff' * (2 * 1024 * 1024))
for off, name in ((0x0, 'bootloader.bin'), (0x8000, 'partition-table.bin'), (0x10000, 'wifi.bin.bin')):
    base = 'idfparts' if name != 'wifi.bin.bin' else d
    p = os.path.join(base, name)
    flash[off:off + os.path.getsize(p)] = open(p, 'rb').read()
open(os.path.join(d, 'flash.bin'), 'wb').write(flash)
print('flash.bin:', len(flash), 'bytes')
PYEOF

EMU_EXTRA=()
if [ -n "${EMU_WIFI_OPEN:-}" ]; then
    # Open soft AP: gate W4 can associate without the supplicant the C3
    # blob does not carry (WPA stops at the 4-way exchange).
    EMU_EXTRA+=(--wifi-auth open)
fi
"$EMU" --chip esp32c3 --firmware "$DIR/flash.bin" \
    --console usb-jtag --timeout ${EMU_TIMEOUT:-60s} \
    "${EMU_EXTRA[@]}" >"$LOG" 2>&1
RC=$?
echo "emu exit=$RC (log: $LOG)"
tr -d '\r' <"$LOG" | grep -vE "^\[INFO|^\[WARN|^\s*$" | tail -30
exit $RC

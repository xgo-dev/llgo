#!/usr/bin/env bash
# Run the bt firmware under esp-emu: merge the pinned bootloader and
# partition table (from the wifi demo's idfparts) with the app image, then
# boot. The application drives USB-Serial/JTAG (esp32s31-flash), so
# --console usb-jtag is required or every print is swallowed.
#
# BLE: --elf bt.bin.elf enables symbol interception; --ble-hci tcp:host:port
# forwards the controller's HCI to a Bumble virtual peer (bumble_peer.py).
#
# LOCKING: the CALLER holds /tmp/esp-emu.lock (mkdir) around the whole
# invocation (see waitlock.py in ../esp-wifi-raw/osal).
set -uo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
EMU="${ESP_EMU:-$HOME/.local/bin/esp-emu}"
LOG="${1:-$DIR/emu-run.log}"

python3 - "$DIR" <<'EOF'
import sys, os
d = sys.argv[1]
wifi = os.path.join(d, '..', 'esp-wifi-raw', 'idfparts')
flash = bytearray(b'\xff' * (4 * 1024 * 1024))
for off, path in ((0x2000, os.path.join(wifi, 'bootloader.bin')),
                  (0x8000, os.path.join(wifi, 'partition-table.bin')),
                  (0x10000, os.path.join(d, 'bt.bin.bin'))):
    flash[off:off + os.path.getsize(path)] = open(path, 'rb').read()
open(os.path.join(d, 'flash.bin'), 'wb').write(flash)
print('flash.bin:', len(flash), 'bytes')
EOF

EMU_EXTRA=()
if [ -n "${EMU_BLE_HCI:-}" ]; then
    EMU_EXTRA+=(--elf "$DIR/bt.bin.elf" --ble-hci "$EMU_BLE_HCI")
fi
"$EMU" --chip esp32s31 --firmware "$DIR/flash.bin" \
    --console usb-jtag --timeout ${EMU_TIMEOUT:-60s} \
    "${EMU_EXTRA[@]}" >"$LOG" 2>&1
RC=$?
echo "emu exit=$RC (log: $LOG)"
tr -d '\r' <"$LOG" | grep -vE "^\[INFO|^\[WARN|^\s*$" | tail -25
exit $RC

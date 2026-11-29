#!/usr/bin/env bash
# Run the net firmware under esp-emu: merge the pinned bootloader and
# partition table (idfparts/, harvested from the same espressif/idf image)
# with the app image at the XIP offsets, then boot.
#
# LOCKING: the CALLER must hold /tmp/esp-emu.lock (mkdir) around the whole
# invocation - this script does not take or release the lock itself, it
# only runs the emulator inside it.
#
# The application drives USB-Serial/JTAG (esp32s31-flash device path), so
# --console usb-jtag is required or every print is swallowed.
#
# HOSTPEER=1 (the acceptance run): inbound TCP host->guest forwarding via
# the emu's hostfwd net option, for the G3 server gate; the host peer
# (host/peersrv) connects to 127.0.0.1:9713 which lands on the firmware's
# 192.168.4.2:9713. UDP host->guest is not forwarded; the G4 UDP round
# trip is firmware->host only (outbound NAT).
set -uo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
EMU="${ESP_EMU:-$HOME/.local/bin/esp-emu}"
LOG="${1:-$DIR/emu-run.log}"

python3 - "$DIR" <<'PYEOF'
import sys, os
d = sys.argv[1]
flash = bytearray(b'\xff' * (4 * 1024 * 1024))
for off, name in ((0x2000, 'bootloader.bin'), (0x8000, 'partition-table.bin'), (0x10000, 'net.bin.bin')):
    p = os.path.join(d, 'idfparts', name) if name != 'net.bin.bin' else os.path.join(d, name)
    flash[off:off + os.path.getsize(p)] = open(p, 'rb').read()
open(os.path.join(d, 'flash.bin'), 'wb').write(flash)
print('flash.bin:', len(flash), 'bytes')
PYEOF

EMU_EXTRA=(--wifi-auth open)
# Open soft AP: the S31 blob ships no supplicant (WPA stops at the 4-way
# exchange), so every wifi association in this pipeline is open.
if [ -n "${HOSTPEER:-}" ]; then
    EMU_EXTRA+=(--net "user,net=192.168.4.0/24,hostfwd=tcp:127.0.0.1:9713-:9713")
fi
if [ -n "${EMU_EXIT_ON:-}" ]; then
    EMU_EXTRA+=(--exit-on "$EMU_EXIT_ON")
fi
if [ -n "${GDBPORT:-}" ]; then
    EMU_EXTRA+=(--gdb "$GDBPORT")
    if [ -n "${GDBHALT:-}" ]; then
        EMU_EXTRA+=(--gdb-halt)
    fi
fi
"$EMU" --chip esp32s31 --firmware "$DIR/flash.bin" \
    --console usb-jtag --timeout ${EMU_TIMEOUT:-90s} \
    "${EMU_EXTRA[@]}" >"$LOG" 2>&1
RC=$?
echo "emu exit=$RC (log: $LOG)"
tr -d '\r' <"$LOG" | grep -vE "^\[INFO|^\[WARN|^\s*$" | tail -40
exit $RC

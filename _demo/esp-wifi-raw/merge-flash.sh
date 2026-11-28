#!/usr/bin/env bash
# Merge the freshly built app image into flash.bin (the 4MB emulator image).
# esp32s31 layout: bootloader@0x2000, partition-table@0x8000, app@0x10000.
# build.sh only emits the app image (wifi.bin.bin); every emu run must go
# through this script or it will silently re-run the stale app (this exact
# trap produced the phantom "mtvt overwrite" investigation round).
set -eu
DIR="$(cd "$(dirname "$0")" && pwd)"
[ -f "$DIR/wifi.bin.bin" ] || { echo "wifi.bin.bin missing - run build.sh first"; exit 1; }
python3 - "$DIR" <<'PYEOF'
import sys
d = sys.argv[1]
app = open(d + '/wifi.bin.bin','rb').read()
f = bytearray(open(d + '/flash.bin','rb').read())
need = 0x10000 + len(app)
if len(f) < need:
    f.extend(b'\xff' * (need - len(f)))
f[0x10000:0x10000+len(app)] = app
open(d + '/flash.bin','wb').write(bytes(f))
print('flash.bin updated: app %d bytes @0x10000' % len(app))
PYEOF

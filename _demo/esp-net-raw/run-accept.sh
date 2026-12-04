#!/usr/bin/env bash
# The full acceptance run: host peer + emu (locked). peergate/emu log tails
# go to the named files.
set -uo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
PEERLOG="${1:-/tmp/peersrv.log}"
EMULOG="${2:-$DIR/emu-accept.log}"

# kill any stale peer holding the ports
pkill -f "peersrv" 2>/dev/null && sleep 1
"$DIR/host/peersrv/peersrv" >"$PEERLOG" 2>&1 &
PEER=$!
sleep 0.5

while ! mkdir /tmp/esp-emu.lock; do sleep 2; done
HOSTPEER=1 EMU_TIMEOUT=${EMU_TIMEOUT:-90s} "$DIR/run-emu.sh" "$EMULOG"
RC=$?
rmdir /tmp/esp-emu.lock
kill $PEER 2>/dev/null
echo "--- peersrv log:"
tr -d '\r' <"$PEERLOG" | grep -v '^$'
exit $RC

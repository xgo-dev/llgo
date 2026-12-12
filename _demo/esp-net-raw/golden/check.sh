#!/usr/bin/env bash
# Verify an emu run log against golden/emu-net-gates.txt. Usage:
#     golden/check.sh <emu log>
# Both sides run through the same normalization (the floaters the golden
# header declares become `*`; event id= lines drop); what remains must be
# byte-identical. drop= stays literal: a nonzero drop is a regression the
# gate text itself would show.
set -uo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
LOG="${1:?usage: golden/check.sh <emu log>}"
normalize() {
    LC_ALL=C tr -d '\r' |
        LC_ALL=C grep -a '^net-raw: ' |
        LC_ALL=C grep -av ' event id= ' |
        sed -E \
            -e 's/(P1 start now_ms=)[0-9]+/\1*/' \
            -e 's/(now\+sem-timeout dt=)[0-9]+( ms)/\1*\2/' \
            -e 's/(sem-signal dt=)[0-9]+( ms)/\1*\2/' \
            -e 's/(dhcp ip=)[0-9.]+/\1x/' \
            -e 's/(mac=)[0-9a-f:]+( tries=)[0-9]+/\1*\2*/' \
            -e 's/(task=0x)[0-9a-f]+( frames=)[0-9]+/\1*\2*/' \
            -e 's/(G2 dial ms=) [0-9]+/\1*/' \
            -e 's/(accepted after ms=) [0-9]+/\1*/' \
            -e 's/(ErrTimeout after ms=) [0-9]+/\1*/' \
            -e 's/(stats tx=)[0-9]+( ring=)[0-9]+( err=0 rx=)[0-9]+/\1*\2*\3*/'
}
normalize <"$LOG" > /tmp/net-golden-actual.txt
normalize <"$DIR/emu-net-gates.txt" | LC_ALL=C grep -av '^#' | LC_ALL=C grep -av '^$' > /tmp/net-golden-want.txt
if diff -u /tmp/net-golden-want.txt /tmp/net-golden-actual.txt; then
    echo "golden OK"
else
    echo "golden MISMATCH" >&2
    exit 1
fi

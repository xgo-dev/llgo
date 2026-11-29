#!/usr/bin/env bash
# Extract the pinned lwIP source tree into lwip/ from the ESP-IDF checkout
# the rest of this pipeline is aligned with (v6.3-dev, commit ad20ded62a2 -
# the same tree the esp-wifi-raw blobs and the pkg/esp/net IDF path come
# from).
#
# Discipline (as the BLE/Classic rounds): the vendored tree is gitignored,
# every file's sha256 lands in lwip/MANIFEST.sha256, and the repo carries
# only this script plus the handwritten port in lwipport/. Regenerate any
# time with:
#     IDF_SRC=~/esp/esp-idf ./extract-lwip.sh
#
# What gets copied, per the NO_SYS=0 build this demo compiles:
#   - src/include/lwip + src/include/netif   the header tree (opt.h pulls
#     the whole family; pruning headers buys nothing and breaks the build)
#   - the core/ipv4/netif/api .c files the lwipopts gate set actually
#     compiles (listed below; dhcp/autoip/igmp/ipv6/raw-socket extras are
#     configured off and stay out of the link)
# The IDF lwip component applies no source patches to these files; the
# vendored tree is the stock lwIP 2.2.0 the IDF build compiles.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
SRC="${IDF_SRC:-$HOME/esp/esp-idf}"
EXPECT_COMMIT=ad20ded62a

commit="$(cd "$SRC" && git rev-parse HEAD 2>/dev/null || true)"
case "$commit" in
    "$EXPECT_COMMIT"*) : ;;
    "")
        echo "error: $SRC is not a git checkout" >&2
        exit 1
        ;;
    *)
        echo "WARNING: $SRC HEAD is $commit, expected $EXPECT_COMMIT*" >&2
        echo "         (blobs/headers of this pipeline are pinned to $EXPECT_COMMIT)" >&2
        ;;
esac

LW="$SRC/components/lwip/lwip/src"
OUT="$DIR/lwip"
rm -rf "$OUT"
mkdir -p "$OUT"

cp -R "$LW/include" "$OUT/include"
mkdir -p "$OUT/core" "$OUT/core/ipv4" "$OUT/netif" "$OUT/api"

for f in def.c dns.c inet_chksum.c init.c ip.c mem.c memp.c netif.c pbuf.c \
         stats.c sys.c tcp.c tcp_in.c tcp_out.c timeouts.c udp.c \
         altcp.c altcp_alloc.c altcp_tcp.c; do
    cp "$LW/core/$f" "$OUT/core/$f"
done

for f in etharp.c icmp.c ip4.c ip4_addr.c ip4_frag.c; do
    cp "$LW/core/ipv4/$f" "$OUT/core/ipv4/$f"
done

for f in ethernet.c; do
    cp "$LW/netif/$f" "$OUT/netif/$f"
done

for f in api_lib.c api_msg.c err.c if_api.c netbuf.c netdb.c netifapi.c \
         sockets.c tcpip.c; do
    cp "$LW/api/$f" "$OUT/api/$f"
done

# the manifest uses paths relative to the demo dir, so the checksums stay
# verifiable from any checkout of the same tree
( cd "$DIR" && find lwip -type f \( -name "*.c" -o -name "*.h" \) | sort | xargs shasum -a 256 \
    > lwip/MANIFEST.sha256 )
lwipver() { grep -m1 "LWIP_VERSION_$1" lwip/include/lwip/init.h | awk '{print $3}'; }
echo "# source: $SRC ($(cd "$SRC" && git rev-parse HEAD)) lwIP $(lwipver MAJOR).$(lwipver MINOR).$(lwipver REVISION)" > lwip/SOURCE.txt
echo "lwip extracted: $(grep -c '\.c$' lwip/MANIFEST.sha256) .c + $(grep -c '\.h$' lwip/MANIFEST.sha256) .h files"

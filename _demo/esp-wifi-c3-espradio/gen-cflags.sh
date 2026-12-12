#!/usr/bin/env bash
# Generate lwipport/cflags.rsp - the clang @response file carrying the full
# -I list for the bare-metal lwIP build (LLGoFiles' "$CFLAGS:" expansion
# does not word-split; a response file gives a real multi-include path, the
# same mechanism the BT demos use).
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
RSP="$DIR/lwipport/cflags.rsp"
: > "$RSP"
inc() { printf -- '-I%s\n' "$1" >> "$RSP"; }

# lwIP headers (vendored from the pinned IDF tree) + the port headers
# (lwip/sys_arch.h, arch/cc.h, arch/perf.h) + lwipopts.h + the OSAL's
# esp header set (netif_wifi.c externs are self-declared, but the OSAL C
# wrappers compile against include-all in their own LLGoFiles expansion -
# this rsp only covers the lwipport package's compilation).
inc "$DIR/lwip/include"
inc "$DIR/lwipport/include"
inc "$DIR/lwipport"

# The fcntl family must resolve to the libc values in EVERY translation
# unit: lwip/sockets.h carries fallback defines (O_NONBLOCK 1, O_RDONLY 2,
# POSIX access modes) behind #ifndef guards, and a sockets.c compiled with
# the fallbacks while net_glue.c uses the libc fcntl.h (O_NONBLOCK 0x4000,
# O_RDONLY 0) makes lwip_fcntl(F_SETFL) reject its own flag and sockets stay
# blocking (observed as errno 88 = ENOSYS on the first Dial). Pre-including
# the libc header pins one value set across the build.
printf -- '-include sys/fcntl.h\n' >> "$RSP"

# warnings the vendored lwIP idioms hit under clang -Werror (the IDF build
# compiles the same files with gcc, which stays silent at this tier)
printf -- '-Wno-unused-but-set-variable\n' >> "$RSP"
printf -- '-Wno-unused-function\n' >> "$RSP"
printf -- '-Wno-unused-variable\n' >> "$RSP"
printf -- '-Wno-address-of-packed-member\n' >> "$RSP"

echo "cflags.rsp: $(grep -c '^-I' "$RSP") include dirs"

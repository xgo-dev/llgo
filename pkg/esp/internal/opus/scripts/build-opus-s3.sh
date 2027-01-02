#!/usr/bin/env bash
# Build libopus_llgo.a for the bare-metal esp32s3 link (Xtensa LX7, windowed
# ABI, fixed point). The sources are the CELT/Opus/SILK lists from the
# esp-opus component's CMakeLists.txt, plus pkg/esp/opus/opus_glue.c.
#
# Toolchain: the ESP-IDF xtensa-esp-elf GCC (esp-clang cannot select a
# constant in celt_decoder.c / VAD.c) with the esp32s3 dynconfig. The archive
# is compiled with -mlongcalls so calls to libc/compiler-rt/ROM helpers stay
# in range in large images. The assembler emits R_XTENSA_ASM_EXPAND markers
# alongside the long-call literal relocations; lld crashes on those markers
# (MergeNoTailSection::writeTo / relocateAlloc), so the post-processing below
# drops the markers while keeping the actual l32r/callx8 relocations.
#
# The Xtensa assembler stores the addend of R_XTENSA_32 relocations in the
# section contents (REL convention) while emitting a RELA section with
# r_addend=0. GNU ld folds the contents into the result; lld uses r_addend
# only, which collapses switch jump tables onto the function entry. After
# compiling, fold each R_XTENSA_32 addend from the contents into the RELA
# entry and zero the contents.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
OUT="$DIR/../_lib-s3/libopus_llgo.a"
SR_ROOT="${SR_ROOT:-/Users/ma6174/gopath/src/github.com/goplus/llgo/_demo/xiaozhi-dev/idfproj/managed_components}"
SRC="${SRC:-$SR_ROOT/78__esp-opus}"
TC="${TC:-$HOME/.espressif/tools/xtensa-esp-elf/esp-15.2.0_20251204/xtensa-esp-elf}"
GCC="$TC/bin/xtensa-esp-elf-gcc"
AR="$TC/bin/xtensa-esp-elf-ar"
DYN="$TC/lib/xtensa_esp32s3.so"
GLUE="$DIR/../../../opus/opus_glue.c"
INC="$DIR/../_inc"
OBJ="$DIR/obj"
mkdir -p "$OBJ" "$(dirname "$OUT")"

FLAGS=(
  "-mdynconfig=$DYN" -O2 -mlongcalls -ffunction-sections -fdata-sections
  -DFIXED_POINT=1 -DDISABLE_FLOAT_API -DHAVE_ALLOCA_H -DHAVE_LRINT
  -DHAVE_LRINTF -DHAVE_MEMORY_H -DUSE_ALLOCA -DOPUS_BUILD -DOPUS_XTENSA_LX7
  -I"$SRC" -I"$SRC/celt" -I"$SRC/silk" -I"$SRC/silk/fixed" -I"$SRC/src"
  -I"$SRC/include" -Wno-unused-command-line-argument -DLLGO_OPUS=1
)

# Source list from the component's CMakeLists.txt (the same lists the IDF
# build uses: CELT/OPUS/SILK and the fixed-point + rtcd silk variants).
python3 - "$SRC/CMakeLists.txt" "$OBJ/srcs.txt" <<'EOF'
import re, sys
t = open(sys.argv[1]).read()
srcs = []
for m in re.finditer(r'set\((CELT_SOURCES|OPUS_SOURCES|SILK_SOURCES|SILK_SOURCES_FIXED|SILK_SOURCES_ARM_RTCD)\b(.*?)\)', t, re.S):
    for line in m.group(2).splitlines():
        line = line.strip()
        if line.endswith(".c"):
            srcs.append(line)
open(sys.argv[2], "w").write("\n".join(srcs) + "\n")
EOF

rm -f "$OBJ"/*.o
n=0
while read -r s; do
  o="$OBJ/$(basename "${s%.c}").o"
  DYLD_LIBRARY_PATH="$TC/lib" "$GCC" "${FLAGS[@]}" -c "$SRC/$s" -o "$o"
  n=$((n + 1))
done < "$OBJ/srcs.txt"

DYLD_LIBRARY_PATH="$TC/lib" "$GCC" "${FLAGS[@]}" -I"$INC" -c "$GLUE" -o "$OBJ/llgo_opus.o"
echo "compiled $n opus sources + glue"

python3 - "$OBJ"/*.o <<'EOF'
import struct, sys
SHT_RELA, SHF_ALLOC, R_XTENSA_32 = 4, 2, 1
for path in sys.argv[1:]:
    data = bytearray(open(path, "rb").read())
    shoff, = struct.unpack_from("<I", data, 0x20)
    shentsize, shnum = struct.unpack_from("<HH", data, 0x2e)
    secs = [struct.unpack_from("<IIIIIIIIII", data, shoff + i * shentsize) for i in range(shnum)]
    for sec in secs:
        _, typ, _, _, off, size, _, info, _, entsize = sec
        if typ != SHT_RELA or entsize != 12 or info >= len(secs):
            continue
        tgt = secs[info]
        if not (tgt[2] & SHF_ALLOC):
            continue
        for j in range(size // 12):
            ent = off + j * 12
            roff, rinfo, addend = struct.unpack_from("<IIi", data, ent)
            if (rinfo & 0xFF) != R_XTENSA_32 or roff + 4 > tgt[5]:
                continue
            val, = struct.unpack_from("<I", data, tgt[4] + roff)
            if val:
                struct.pack_into("<I", data, ent + 8, (addend + val) & 0xFFFFFFFF)
                struct.pack_into("<I", data, tgt[4] + roff, 0)
    open(path, "wb").write(data)
EOF

# Remove the R_XTENSA_ASM_EXPAND marker relocations that GCC emits with
# -mlongcalls. The paired R_XTENSA_SLOT0_OP relocation against the .literal
# pool already carries the long-call address, so the marker is only needed by
# linkers that perform Xtensa call relaxation (lld crashes on it).
python3 - "$OBJ"/*.o <<'EOF'
import struct, sys
SHT_RELA, R_XTENSA_ASM_EXPAND = 4, 11
for path in sys.argv[1:]:
    data = bytearray(open(path, "rb").read())
    shoff, = struct.unpack_from("<I", data, 0x20)
    shentsize, shnum = struct.unpack_from("<HH", data, 0x2e)
    for i in range(shnum):
        shp = shoff + i * shentsize
        _, typ, _, _, off, size, _, _, _, entsize = struct.unpack_from("<IIIIIIIIII", data, shp)
        if typ != SHT_RELA or entsize != 12:
            continue
        kept = bytearray()
        dropped = 0
        for j in range(size // 12):
            ent = bytes(data[off + j * 12:off + (j + 1) * 12])
            rinfo, = struct.unpack_from("<I", ent, 4)
            if (rinfo & 0xFF) == R_XTENSA_ASM_EXPAND:
                dropped += 1
            else:
                kept += ent
        if dropped:
            data[off:off + len(kept)] = kept
            struct.pack_into("<I", data, shp + 20, len(kept))
    open(path, "wb").write(data)
EOF

rm -f "$OUT"
"$AR" rcs "$OUT" "$OBJ"/*.o
echo "wrote $OUT ($(stat -f%z "$OUT") bytes)"

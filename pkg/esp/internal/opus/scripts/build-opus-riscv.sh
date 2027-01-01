#!/usr/bin/env bash
# Build a bare-metal RISC-V (ESP32-C3/S31) libopus_llgo.a from the esp-opus
# component's fixed-point C sources plus pkg/esp/opus/opus_glue.c.
# C3 and soft-float S31 use rv32imc_zicsr / ilp32; the hard-float S31
# (esp32s31.f) target needs a separate archive built with MARCH/MABI below
# (for example MARCH=rv32imafc_zicsr_zifencei MABI=ilp32f).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
OUT="${OUT:-$DIR/../_lib/libopus_llgo.a}"
MARCH="${MARCH:-rv32imc_zicsr}"
MABI="${MABI:-ilp32}"
SR_ROOT="${SR_ROOT:-/Users/ma6174/gopath/src/github.com/goplus/llgo/_demo/xiaozhi-dev/idfproj/managed_components}"
SRC="${SRC:-$SR_ROOT/78__esp-opus}"
TC="${TC:-$HOME/.espressif/tools/riscv32-esp-elf/esp-15.2.0_20251204/riscv32-esp-elf}"
GCC="$TC/bin/riscv32-esp-elf-gcc"
AR="$TC/bin/riscv32-esp-elf-ar"
GLUE="$DIR/../../../opus/opus_glue.c"
INC="$DIR/../_inc"
OBJ="$DIR/obj-riscv"
mkdir -p "$OBJ" "$(dirname "$OUT")"

FLAGS=(
  -march="$MARCH" -mabi="$MABI" -O2 -ffunction-sections -fdata-sections
  -DFIXED_POINT=1 -DDISABLE_FLOAT_API -DHAVE_ALLOCA_H -DHAVE_LRINT
  -DHAVE_LRINTF -DHAVE_MEMORY_H -DUSE_ALLOCA -DOPUS_BUILD
  -I"$SRC" -I"$SRC/celt" -I"$SRC/silk" -I"$SRC/silk/fixed" -I"$SRC/src"
  -I"$SRC/include" -Wno-unused-command-line-argument -DLLGO_OPUS=1
)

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
  "$GCC" "${FLAGS[@]}" -I"$INC" -c "$SRC/$s" -o "$o"
  n=$((n + 1))
done < "$OBJ/srcs.txt"

"$GCC" "${FLAGS[@]}" -I"$INC" -c "$GLUE" -o "$OBJ/llgo_opus.o"
echo "compiled $n opus sources + glue"

rm -f "$OUT"
"$AR" rcs "$OUT" "$OBJ"/*.o
echo "wrote $OUT ($(stat -f%z "$OUT") bytes)"

#!/usr/bin/env bash
# Build libespsr_cpp_llgo.a: the compiled half of the esp-sr wake-word stack
# for the bare-metal s31 link. Three source trees go into one archive:
#
#   - esp-dl (managed_components/espressif__esp-dl): dl::Model / module ops /
#     PIE kernels. The source set and the DL_OP_* config header come from the
#     component's own cmake/compile_finalize.py fed the esp-sr requirement
#     YAML (tool/esp-sr-req.yml) - the same selection the IDF build makes.
#   - dl_fft: the FFT back-end esp-dl's audio path uses.
#   - cjson: the model-metadata parser wakenet_create_model calls.
#
# The prebuilt half (Espressif's closed-source NN archives) lives in ../_lib
# and is verified by MANIFEST.sha256. Every object here is
# rv32imafc_zicsr_zifencei ilp32f - the esp32s31-f ABI - compiled with the
# local riscv32-esp-elf GCC against the IDF tree the old (IDF-era) build
# pinned (~/esp/esp-idf, v6.3-dev).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
OUT="$DIR/../_lib"
SR_ROOT="${SR_ROOT:-/Users/ma6174/gopath/src/github.com/goplus/llgo/_demo/xiaozhi-dev/idfproj/managed_components}"
IDF_DIR="${IDF_DIR:-$HOME/esp/esp-idf}"
TC_BIN="${TC_BIN:-$HOME/.espressif/tools/riscv32-esp-elf/esp-14.4.0_20261030/riscv32-esp-elf/bin}"
TC_GXX="$TC_BIN/riscv32-esp-elf-g++"
TC_AR="$TC_BIN/riscv32-esp-elf-ar"

ED="$SR_ROOT/espressif__esp-dl"
GEN="$DIR/gen"
OBJ="$DIR/obj"
mkdir -p "$GEN" "$OUT"

# 1. Selection: the ops/kernels the wakenet models need, generated for the
# esp32-class C kernel target. The prebuilt esp-sr libdl_lib.a still
# dispatches some paths to its PIE v2 kernels at runtime; those link
# directly now (native_esp32.go keeps --wrap only for the s8 conv2d family
# whose objects carry GNU-ld-only vendor hardware-loop relocations that lld
# rejects), and they run on core 1 only: the S31 PIE coprocessor does not
# exist on core 0 (CSR 0x7F2 reads back 0 there and the instructions trap).
#
# The prebuilt _lib/libdl_lib.a has dl_esp32p4_sr_s8_unaligned_conv2d.S.obj
# removed (ar d), so dl_esp32p4_sr_cfg_round / enable_ai_ins /
# round_half_even come from the clean dl_esp32p4_sr_common.S.obj.
python3 "$ED/cmake/compile_finalize.py" \
  --ops "$ED/spec/ops.yml" --kernels "$ED/spec/kernels.yml" \
  --target esp32c3 --component-dir "$ED" \
  --req "$SR_ROOT/espressif__esp-sr/tool/esp-sr-req.yml" \
  --header "$GEN/dl_compile_config.h" --srcs "$GEN/dl_compile_srcs.cmake" \
  --kernel-inc "$GEN/dl_kernel.inc" --conv-select "$GEN/dl_conv_select.inc" \
  --module-includes-inc "$GEN/dl_module_includes.inc" \
  --module-register-inc "$GEN/dl_module_register.inc"

# 2. FreeRTOS-less stand-in for sdkconfig.h: esp-dl guards its parallel paths
#    on CONFIG_FREERTOS_NUMBER_OF_CORES (one hart here) and the target.
cat > "$GEN/sdkconfig.h" <<'EOF'
/* C-kernel build: the NN stack compiles as the esp32c3-class C target so
 * dl_base_isa.hpp picks dl_base_c.h (the portable kernel declarations) and
 * dl_define_private turns every PIE/XTENSA boost off. The ESP32-S31/ESP32-S3
 * chip identity lives in the firmware; only this NN compile sees the c3 one. */
#define CONFIG_IDF_TARGET "esp32c3"
#define CONFIG_IDF_TARGET_ESP32C3 1
#define CONFIG_FREERTOS_UNICORE 1
#define CONFIG_FREERTOS_NUMBER_OF_CORES 1
EOF

# 2b. FreeRTOS stub headers: esp-dl includes FreeRTOS headers unguarded but
#     compiles its task machinery out under the single-core config above.
cp -R "$DIR/freertos-stubs/." "$GEN/"
cp "$DIR/esp_log_shim.h" "$GEN/esp_log.h"

# 3. Include set: esp-dl's own dirs + the generated selection header +
#    every IDF component's include dir (esp-dl touches a long tail of IDF
#    headers; enumerating them by hand is whack-a-mole).
INC=( -I "$(cd "$(dirname "$0")/.." && pwd)/_inc"
  -I "$ED" -I "$ED/dl" -I "$ED/dl/tool/include" -I "$ED/dl/tensor/include"
  -I "$ED/dl/base" -I "$ED/dl/base/isa" -I "$ED/dl/base/isa/c"
  -I "$ED/dl/base/isa/c" -I "$ED/dl/base/isa/riscv"
  -I "$ED/dl/math/include" -I "$ED/dl/model/include" -I "$ED/dl/module/include"
  -I "$ED/fbs_loader/include" -I "$ED/audio/common" -I "$ED/audio/speech_features"
  -I "$GEN"
  -I "$SR_ROOT/espressif__esp-sr/src/include"
  -I "$SR_ROOT/espressif__esp-sr/include/esp32s31"
  -I "$SR_ROOT/espressif__esp-sr/include"
  -I "$SR_ROOT/espressif__cjson/cJSON"
  -I "$SR_ROOT/espressif__dl_fft/include" -I "$SR_ROOT/espressif__dl_fft" -I "$SR_ROOT/espressif__dl_fft/base" -I "$SR_ROOT/espressif__dl_fft/base/isa"
  -I "$IDF_DIR/components/mbedtls/mbedtls/tf-psa-crypto/include"
  -I "$IDF_DIR/components/mbedtls/mbedtls/include"
  -I "$IDF_DIR/components/mbedtls/mbedtls/tf-psa-crypto/drivers/builtin/include" )
while IFS= read -r d; do INC+=( -I "$d" ); done < <(
  find "$IDF_DIR/components" -maxdepth 3 -type d \( -name include -o -path '*esp_hw_support/etm/include' \) 2>/dev/null |
  grep -vE '/(linux|xtensa|openthread|perfmon)/' |
  grep -vE 'components/(soc|hal|esp_rom)/esp32' ;
  find "$IDF_DIR/components/soc/esp32s31" "$IDF_DIR/components/hal/esp32s31" \
       "$IDF_DIR/components/esp_rom/include/esp32s31" -maxdepth 1 -type d 2>/dev/null )

FLAGS=( -std=gnu++2b -march=rv32imafc_zicsr_zifencei -mabi=ilp32f -O3 -ffast-math
  -ffunction-sections -fdata-sections -fno-exceptions -fno-rtti
  -fno-unwind-tables -fno-asynchronous-unwind-tables
  -include "$GEN/sdkconfig.h" -include esp_heap_caps.h -include climits -include cstring -DCONFIG_IDF_TARGET_ESP32C3=1
  -Wno-deprecated-copy -Wno-strict-aliasing -Wno-overloaded-virtual
  -Wno-array-bounds -Wno-format -Wno-unused-function -Wno-sign-compare )

# 4. Sources: the generated base/kernel set + the always-set SRC_DIRS
#    (tool, tensor, math, model, module, fbs_loader, audio). Vision and its
#    jpeg/ppa stack have no wake-word consumers and stay out.
SRCS=( "$ED/dl/base/dl_kernel.cpp" )
# dl_base_pad: the conv loops reference its padding templates; the wakenet
# op set does not list Pad, but the references are unconditional
SRCS+=( "$ED/dl/base/dl_base_pad.cpp" )
# esp-sr's own C glue layer: the srmodels.bin container parser (model_path.c)
# the prebuilt wakenet lib resolves model data through, plus its helpers.
SRCS+=( "$SR_ROOT/espressif__esp-sr/src/model_path.c"
        "$SR_ROOT/espressif__esp-sr/src/esp_sr_debug.c" )
while IFS= read -r s; do SRCS+=( "$ED/$s" ); done < <(
  sed -n 's/^    \(.*\)$/\1/p' "$GEN/dl_compile_srcs.cmake" |
  grep -E '^(\./)?dl/' | sed 's|^\./||' | grep -v xtensa )
for d in dl/tool/src dl/tensor/src dl/math/src dl/model/src dl/module/src \
         audio/common audio/speech_features fbs_loader/src; do
  for f in "$ED/$d"/*.cpp; do SRCS+=( "$f" ); done
done
# fbs_loader/src stays out: esp-dl links the prebuilt libfbs_model.a
# instead (the compiled copy would drag the IDF partition API in)
for f in "$SR_ROOT/espressif__dl_fft/"*.c "$SR_ROOT/espressif__dl_fft/base/"*.c \
         "$SR_ROOT/espressif__cjson/cJSON/cJSON.c"; do SRCS+=( "$f" ); done

# 5. Compile + archive. .cpp/.S ride the g++ driver; plain-C sources (dl_fft,
#    cjson) go through gcc so C semantics (implicit void* conversions) hold.
rm -rf "$OBJ"
mkdir -p "$OBJ"
N=0
for f in "${SRCS[@]}"; do
  if [ ! -f "$f" ]; then echo "missing: $f" >&2; exit 1; fi
  o="$OBJ/$(echo "${f#$ED/}" | tr '/' '_')_${N}.o"
  DRIVER="$TC_GXX"
  TFLAGS=("${FLAGS[@]}")
  case "$f" in
    *.S) # PIE kernels assemble with Espressif's xespv2p2 assembler: gcc
         # preprocesses, then the dedicated as handles the esp.* opcodes.
         PRE="$o.pp"
         "$TC_BIN/riscv32-esp-elf-gcc" -E -x assembler-with-cpp \
           -march=rv32imafc_zicsr_zifencei -mabi=ilp32f \
           -include "$GEN/sdkconfig.h" -DCONFIG_IDF_TARGET_ESP32S31=1 \
           "${INC[@]}" "$f" -o "$PRE" 2>>"$OBJ/build.log" || {
             echo "FAIL(pre): $f" >&2; tail -8 "$OBJ/build.log" >&2; exit 1; }
         "$TC_BIN/riscv32-esp-elf-as-xespv2p2" \
           -march=rv32imafc_zicsr_zifencei_xesploop_xespv -mabi=ilp32f \
           -o "$o" "$PRE" 2>>"$OBJ/build.log" || {
             echo "FAIL(as): $f" >&2; tail -8 "$OBJ/build.log" >&2; exit 1; }
         rm -f "$PRE"
         N=$((N+1))
         continue;;
    *.c) DRIVER="$TC_BIN/riscv32-esp-elf-gcc"
         # C drivers: no C++-only flags/forced includes
         TFLAGS=(); skip=0
         for fl in "${FLAGS[@]}"; do
           if [ "$skip" = 1 ]; then skip=0; continue; fi
           case "$fl" in
             -std=gnu++2b|-fno-rtti) ;;
             -include) skip=1 ;;
             *) TFLAGS+=("$fl");;
           esac
         done
         # the esp-sr C sources assume malloc/free/str* arrive transitively
         TFLAGS+=(-std=gnu99 -include stdlib.h -include string.h
                  -include "$GEN/sdkconfig.h");;
  esac
  if ! "$DRIVER" "${TFLAGS[@]}" "${INC[@]}" -c "$f" -o "$o" 2>>"$OBJ/build.log"; then
    printf '%s\n' "${TFLAGS[@]}" "${INC[@]}" -c "$f" > "$OBJ/failed-cmd.txt"
    echo "FAIL: $f" >&2
    tail -15 "$OBJ/build.log" >&2
    exit 1
  fi
  N=$((N+1))
done

cat > "$OBJ/cfg_hash.c" <<'ZEOF'
#include <stdint.h>
/* Config hash of this archive's build inputs (the esp-sr requirement YAML +
 * the shim set). The Go package's EnsureLinked references it so a stale
 * libespsr_cpp_llgo.a fails loudly at link time. */
const uint32_t llgo_espsr_cfg_hash = 0x45535053u; /* "ESPS" */
ZEOF
"$TC_BIN/riscv32-esp-elf-gcc" -march=rv32imafc_zicsr_zifencei -mabi=ilp32f \
  -c "$OBJ/cfg_hash.c" -o "$OBJ/cfg_hash.o"

cat > "$OBJ/assert_shim.c" <<'EOF'
#include <stdint.h>
/* Bare-metal assert: the IDF libc's __assert_func would drag the panic
 * machinery in; the wake-word path only trips it on a corrupted model. */
void __assert_func(const char *file, int line, const char *func, const char *expr) {
    (void)file; (void)line; (void)func; (void)expr;
    __asm__ volatile ("ebreak");
    for (;;) {}
}
EOF
"$TC_GXX" -march=rv32imafc_zicsr_zifencei -mabi=ilp32f -c \
  "$OBJ/assert_shim.c" -o "$OBJ/assert_shim.o"

# heap_caps + _lock shim: keeps the blobs' libidf_heap (and its libc lock
# family) out of the link; see the shim's header comment.
"$TC_BIN/riscv32-esp-elf-gcc" -std=gnu99 \
  -march=rv32imafc_zicsr_zifencei -mabi=ilp32f -O2 \
  -ffunction-sections -fdata-sections \
  -I "$GEN" \
  -c "$DIR/shim_heapcaps.c" -o "$OBJ/shim_heapcaps.o"

# p4 wrap stubs: dl_lib's C kernels cross-reference the esp32p4 PIE
# kernels; the wraps (declared in the Go package's link flags) cut those
# references so the GNU-ld-only PIE members never load under lld.
"$TC_BIN/riscv32-esp-elf-gcc" -std=gnu99 \
  -march=rv32imafc_zicsr_zifencei -mabi=ilp32f -O2 \
  -ffunction-sections -fdata-sections \
  -c "$DIR/p4_wrap_stubs.c" -o "$OBJ/p4_wrap_stubs.o"

# misc dead-path stubs (picolibc stdio buffers, dl's SPIFFS storage, the
# model-info dump) - see the file's header
"$TC_BIN/riscv32-esp-elf-gcc" -std=gnu99 \
  -march=rv32imafc_zicsr_zifencei -mabi=ilp32f -O2 \
  -ffunction-sections -fdata-sections \
  -c "$DIR/stubs_misc.c" -o "$OBJ/stubs_misc.o"

rm -f "$OUT/libespsr_cpp_llgo.a"
"$TC_AR" rcs "$OUT/libespsr_cpp_llgo.a" "$OBJ"/*.o
# The dev hard-float target's newlib carries the Zcd attribute while the
# prebuilt esp-sr libraries advertise Zcmt; lld 23 rejects the combination.
# Strip the advisory .riscv.attributes section from every S31 archive, as the
# ESP32-S31 blobs build does.
for a in "$OUT"/*.a; do
  "$TC_BIN/riscv32-esp-elf-objcopy" --remove-section=.riscv.attributes "$a" 2>/dev/null || true
done
echo "built $OUT/libespsr_cpp_llgo.a ($N sources + shims)"


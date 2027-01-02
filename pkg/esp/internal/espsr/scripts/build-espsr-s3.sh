#!/usr/bin/env bash
# Build the esp-sr wake-word stack for the bare-metal esp32s3 link (Xtensa
# LX7). Three groups of archives land in ../_lib-s3:
#
#   - the prebuilt esp-sr archives (lib/esp32s3): libwakenet.a, libdl_lib.a,
#     libc_speech_features.a, libhufzip.a, plus esp-dl's prebuilt
#     fbs_loader/lib/esp32s3/libfbs_model.a;
#   - libespsr_cpp_llgo.a: the compiled half (esp-dl dl::Model/module ops on
#     the C-kernel selection, dl_fft, cjson, esp-sr's srmodels.bin container
#     parser model_path.c, the heap_caps/assert/misc shims);
#   - libespsr_gnu.a: the libstdc++/libgcc slice the C++ set needs.
#
# The Xtensa assembler stores the addend of R_XTENSA_32 relocations in the
# section contents (REL convention) while emitting a RELA section with
# r_addend=0. GNU ld folds the contents into the result; lld uses r_addend
# only, which collapses switch jump tables onto the function entry. Every
# prebuilt archive is rewritten through fix-xtensa-rela.py after copying,
# and the freshly compiled objects go through the same fix.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
OUT="$DIR/../_lib-s3"
SR_ROOT="${SR_ROOT:-/Users/ma6174/gopath/src/github.com/goplus/llgo/_demo/xiaozhi-dev/idfproj/managed_components}"
IDF_DIR="${IDF_DIR:-$HOME/esp/esp-idf}"
TC="${TC:-$HOME/.espressif/tools/xtensa-esp-elf/esp-15.2.0_20251204/xtensa-esp-elf}"
TC_BIN="$TC/bin"
TC_GCC="$TC_BIN/xtensa-esp-elf-gcc"
TC_GXX="$TC_BIN/xtensa-esp-elf-g++"
TC_AR="$TC_BIN/xtensa-esp-elf-ar"
DYN="$TC/lib/xtensa_esp32s3.so"

ED="$SR_ROOT/espressif__esp-dl"
GEN="$DIR/gen"
OBJ="$DIR/obj-s3"
mkdir -p "$GEN" "$OBJ" "$OUT"

# 1. Prebuilt archives for esp32s3 + the REL->RELA fix.
cp -f "$SR_ROOT/espressif__esp-sr/lib/esp32s3/libwakenet.a" \
      "$SR_ROOT/espressif__esp-sr/lib/esp32s3/libdl_lib.a" \
      "$SR_ROOT/espressif__esp-sr/lib/esp32s3/libc_speech_features.a" \
      "$SR_ROOT/espressif__esp-sr/lib/esp32s3/libhufzip.a" \
      "$SR_ROOT/espressif__esp-dl/fbs_loader/lib/esp32s3/libfbs_model.a" \
      "$OUT/"
python3 "$DIR/fix-xtensa-rela.py" "$OUT"/*.a

# 2. FreeRTOS-less stand-in for sdkconfig.h: esp-dl guards its parallel paths
#    on CONFIG_FREERTOS_NUMBER_OF_CORES (one core here) and the target. The
#    C-kernel selection (esp32c3 identity) keeps the esp32p4 PIE kernels out
#    and matches the compiled half on the S31 side.
if [ ! -f "$GEN/dl_compile_config.h" ]; then
  python3 "$ED/cmake/compile_finalize.py" \
    --ops "$ED/spec/ops.yml" --kernels "$ED/spec/kernels.yml" \
    --target esp32c3 --component-dir "$ED" \
    --req "$SR_ROOT/espressif__esp-sr/tool/esp-sr-req.yml" \
    --header "$GEN/dl_compile_config.h" --srcs "$GEN/dl_compile_srcs.cmake" \
    --kernel-inc "$GEN/dl_kernel.inc" --conv-select "$GEN/dl_conv_select.inc" \
    --module-includes-inc "$GEN/dl_module_includes.inc" \
    --module-register-inc "$GEN/dl_module_register.inc"
fi
cat > "$GEN/sdkconfig.h" <<'EOF'
/* C-kernel build: the NN stack compiles as the esp32c3-class C target so
 * dl_base_isa.hpp picks dl_base_c.h (the portable kernel declarations) and
 * dl_define_private turns every PIE/XTENSA boost off. The ESP32-S3 chip
 * identity lives in the firmware; only this NN compile sees the c3 one. */
#define CONFIG_IDF_TARGET "esp32c3"
#define CONFIG_IDF_TARGET_ESP32C3 1
#define CONFIG_FREERTOS_UNICORE 1
#define CONFIG_FREERTOS_NUMBER_OF_CORES 1
EOF
cp -R "$DIR/freertos-stubs/." "$GEN/"
cp "$DIR/esp_log_shim.h" "$GEN/esp_log.h"

# 3. Include set: esp-dl's own dirs + the generated selection header +
#    every IDF component's include dir (the xtensa component's headers are
#    needed for esp_cpu.h on this target).
# _inc first: its model_path.h carries the ESP_PLATFORM partition pointer
# slot (the prebuilt libs are built with ESP_PLATFORM), so the container
# parser's srmodel_list_t layout matches the glue's.
INC=( -I "$DIR/../_inc" -I "$ED" -I "$ED/dl" -I "$ED/dl/tool/include" -I "$ED/dl/tensor/include"
  -I "$ED/dl/base" -I "$ED/dl/base/isa" -I "$ED/dl/base/isa/c"
  -I "$ED/dl/math/include" -I "$ED/dl/model/include" -I "$ED/dl/module/include"
  -I "$ED/fbs_loader/include" -I "$ED/audio/common" -I "$ED/audio/speech_features"
  -I "$GEN"
  -I "$SR_ROOT/espressif__esp-sr/src/include"
  -I "$SR_ROOT/espressif__esp-sr/include/esp32s3"
  -I "$SR_ROOT/espressif__esp-sr/include"
  -I "$SR_ROOT/espressif__cjson/cJSON"
  -I "$SR_ROOT/espressif__dl_fft/include" -I "$SR_ROOT/espressif__dl_fft" -I "$SR_ROOT/espressif__dl_fft/base" -I "$SR_ROOT/espressif__dl_fft/base/isa"
  -I "$IDF_DIR/components/mbedtls/mbedtls/tf-psa-crypto/include"
  -I "$IDF_DIR/components/mbedtls/mbedtls/include"
  -I "$IDF_DIR/components/mbedtls/mbedtls/tf-psa-crypto/drivers/builtin/include" )
while IFS= read -r d; do INC+=( -I "$d" ); done < <(
  find "$IDF_DIR/components" -maxdepth 3 -type d \( -name include -o -path '*esp_hw_support/etm/include' \) 2>/dev/null |
  grep -vE '/(linux|openthread|perfmon)/' |
  grep -vE 'components/(soc|hal|esp_rom)/esp32' ;
  find "$IDF_DIR/components/soc/esp32s3" "$IDF_DIR/components/hal/esp32s3" \
       "$IDF_DIR/components/esp_rom/include/esp32s3" -maxdepth 1 -type d 2>/dev/null )

FLAGS=( -std=gnu++2b "-mdynconfig=$DYN" -O3 -ffast-math -mlongcalls -mtext-section-literals
  -ffunction-sections -fdata-sections -fno-exceptions -fno-rtti
  -fno-unwind-tables -fno-asynchronous-unwind-tables
  -include "$GEN/sdkconfig.h" -include esp_heap_caps.h -include climits -include cstring -DCONFIG_IDF_TARGET_ESP32C3=1
  -Wno-deprecated-copy -Wno-strict-aliasing -Wno-overloaded-virtual
  -Wno-array-bounds -Wno-format -Wno-unused-function -Wno-sign-compare )

# 4. Sources: the generated base/kernel set (C kernels only - the .S
#    kernels are the xtensa/tie728 ones the prebuilt libdl_lib already
#    carries), the always-set SRC_DIRS and esp-sr's C glue.
SRCS=( "$ED/dl/base/dl_kernel.cpp" "$ED/dl/base/dl_base_pad.cpp"
       "$SR_ROOT/espressif__esp-sr/src/model_path.c"
       "$SR_ROOT/espressif__esp-sr/src/esp_sr_debug.c" )
while IFS= read -r s; do SRCS+=( "$ED/$s" ); done < <(
  sed -n 's/^    \(.*\)$/\1/p' "$GEN/dl_compile_srcs.cmake" |
  grep -E '^(\./)?dl/' | sed 's|^\./||' | grep -vE '\.S$' )
for d in dl/tool/src dl/tensor/src dl/math/src dl/model/src dl/module/src \
         audio/common audio/speech_features fbs_loader/src; do
  for f in "$ED/$d"/*.cpp; do SRCS+=( "$f" ); done
done
for f in "$SR_ROOT/espressif__dl_fft/"*.c "$SR_ROOT/espressif__dl_fft/base/"*.c \
         "$SR_ROOT/espressif__cjson/cJSON/cJSON.c"; do SRCS+=( "$f" ); done

# 5. Compile + archive.
rm -rf "$OBJ"
mkdir -p "$OBJ"
N=0
for f in "${SRCS[@]}"; do
  if [ ! -f "$f" ]; then echo "missing: $f" >&2; exit 1; fi
  o="$OBJ/$(echo "${f#$ED/}" | tr '/' '_')_${N}.o"
  DRIVER="$TC_GXX"
  TFLAGS=("${FLAGS[@]}")
  case "$f" in
    *.c) DRIVER="$TC_GCC"
         TFLAGS=(); skip=0
         for fl in "${FLAGS[@]}"; do
           if [ "$skip" = 1 ]; then skip=0; continue; fi
           case "$fl" in
             -std=gnu++2b|-fno-rtti) ;;
             -include) skip=1 ;;
             *) TFLAGS+=("$fl");;
           esac
         done
         TFLAGS+=(-std=gnu99 -include stdlib.h -include string.h
                  -include "$GEN/sdkconfig.h");;
  esac
  if ! DYLD_LIBRARY_PATH="$TC/lib" "$DRIVER" "${TFLAGS[@]}" "${INC[@]}" -c "$f" -o "$o" 2>>"$OBJ/build.log"; then
    echo "FAIL: $f" >&2
    tail -15 "$OBJ/build.log" >&2
    exit 1
  fi
  N=$((N+1))
done

cat > "$OBJ/cfg_hash.c" <<'ZEOF'
#include <stdint.h>
/* Config hash of this archive's build inputs. The Go package's EnsureLinked
 * references it so a stale libespsr_cpp_llgo.a fails loudly at link time. */
const uint32_t llgo_espsr_cfg_hash = 0x45535053u; /* "ESPS" */
ZEOF
cat > "$OBJ/assert_shim.c" <<'ZEOF'
#include <stdint.h>
/* Bare-metal assert: the IDF libc's __assert_func would drag the panic
 * machinery in; the wake-word path only trips it on a corrupted model. */
void __assert_func(const char *file, int line, const char *func, const char *expr) {
    (void)file; (void)line; (void)func; (void)expr;
    for (;;) {}
}
ZEOF
DYLD_LIBRARY_PATH="$TC/lib" "$TC_GCC" "-mdynconfig=$DYN" -c "$OBJ/cfg_hash.c" -o "$OBJ/cfg_hash.o"
DYLD_LIBRARY_PATH="$TC/lib" "$TC_GCC" "-mdynconfig=$DYN" -c "$OBJ/assert_shim.c" -o "$OBJ/assert_shim.o"
# heap_caps + _lock shim: keeps the blobs' libidf_heap (and its libc lock
# family) out of the link; see the shim's header comment.
DYLD_LIBRARY_PATH="$TC/lib" "$TC_GCC" -std=gnu99 "-mdynconfig=$DYN" -O2 -mlongcalls \
  -ffunction-sections -fdata-sections -I "$GEN" \
  -c "$DIR/shim_heapcaps.c" -o "$OBJ/shim_heapcaps.o"
# misc dead-path stubs (picolibc stdio buffers, dl's SPIFFS storage, the
# model-info dump)
DYLD_LIBRARY_PATH="$TC/lib" "$TC_GCC" -std=gnu99 "-mdynconfig=$DYN" -O2 -mlongcalls \
  -ffunction-sections -fdata-sections \
  -c "$DIR/stubs_misc.c" -o "$OBJ/stubs_misc.o"
# weak S3 stand-ins (esp_log, ROM cache preload, FreeRTOS queue, plain
# heap_caps trio) - see the file's header
DYLD_LIBRARY_PATH="$TC/lib" "$TC_GCC" -std=gnu99 "-mdynconfig=$DYN" -O2 -mlongcalls \
  -ffunction-sections -fdata-sections \
  -c "$DIR/shim_s3.c" -o "$OBJ/shim_s3.o"

# 6. Fold R_XTENSA_32 addends from section contents into r_addend, then
#    archive the compiled half.
python3 "$DIR/fix-xtensa-rela.py" "$OBJ"/*.o
rm -f "$OUT/libespsr_cpp_llgo.a"
"$TC_AR" rcs "$OUT/libespsr_cpp_llgo.a" "$OBJ"/*.o
echo "built $OUT/libespsr_cpp_llgo.a ($N sources + shims)"

# 7. GNU slice (libstdc++/libgcc/libm) for the xtensa toolchain, then the
#    same REL/ASM_EXPAND fix on the extracted toolchain members.
python3 "$DIR/extract-gnu-s3.py"
python3 "$DIR/fix-xtensa-rela.py" "$OUT/libespsr_gnu.a"

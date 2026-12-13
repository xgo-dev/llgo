#!/usr/bin/env bash
# Extract the minimal NimBLE host + GAP/GATT services + tinycrypt C sources
# pinned to ESP-IDF v6.1.1 into _src/ (ignored by standard `go build`/`go test`,
# compiled on demand only when a bare-metal program imports pkg/esp/ble).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/esp-idf}"
IDF_TAG="${IDF_TAG:-v6.1.1}"
OUT="$DIR/_src"

if [ ! -d "$IDF_PATH/.git" ]; then
  echo "error: IDF_PATH ($IDF_PATH) is not an esp-idf git repo" >&2
  exit 1
fi

NIMBLE_SHA="$(git -C "$IDF_PATH" ls-tree "$IDF_TAG" components/bt/host/nimble/nimble | awk '{print $3}')"
echo "Extracting NimBLE from ESP-IDF $IDF_TAG (nimble=$NIMBLE_SHA)..."

rm -rf "$OUT"
mkdir -p "$OUT/nimble" "$OUT/port" "$OUT/tinycrypt"

# 1. NimBLE host, transport, GAP/GATT services, porting headers/sources (from submodule)
git -C "$IDF_PATH/components/bt/host/nimble/nimble" archive "$NIMBLE_SHA" \
  nimble/include \
  nimble/host/include \
  nimble/host/src \
  nimble/host/util/include \
  nimble/host/util/src \
  nimble/host/services/gap/include \
  nimble/host/services/gap/src \
  nimble/host/services/gatt/include \
  nimble/host/services/gatt/src \
  nimble/host/store/ram/include \
  nimble/host/store/ram/src \
  nimble/host/store/config/src/ble_store_config_priv.h \
  nimble/transport/include \
  nimble/transport/src/transport.c \
  porting/nimble/include \
  porting/nimble/src/endian.c \
  porting/nimble/src/mem.c \
  porting/nimble/src/os_mbuf.c \
  | tar -x -C "$OUT/nimble"

# Remove unused subdirs (tests, pkg.yml, etc.)
find "$OUT/nimble" -type d \( -name test -o -name tests \) -exec rm -rf {} + 2>/dev/null || true
find "$OUT/nimble" -type f \( -name "pkg.yml" -o -name "syscfg.yml" -o -name "*.md" \) -delete

# 2. ESP-IDF NimBLE port config, mempool/msys, and tinycrypt (for SMP)
git -C "$IDF_PATH" archive "$IDF_TAG" \
  components/bt/host/nimble/port/include/esp_nimble_cfg.h \
  components/bt/host/nimble/port/include/esp_nimble_mem.h \
  components/bt/porting/include \
  components/bt/porting/mem/os_mempool.c \
  components/bt/porting/mem/os_msys_init.c \
  components/bt/common/tinycrypt/include \
  components/bt/common/tinycrypt/src \
  components/bt/common/tinycrypt/port/esp_tinycrypt_port.c \
  components/bt/common/tinycrypt/port/esp_tinycrypt_port.h \
  | tar -x --strip-components=2 -C "$OUT/port"

du -sh "$OUT"
find "$OUT" -name "*.c" | wc -l | xargs echo "C files:"
find "$OUT" -name "*.h" | wc -l | xargs echo "H files:"

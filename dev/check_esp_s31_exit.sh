#!/usr/bin/env bash
# Regress ESP32-S31 main return with esp-emu >= 1.6.0, using an existing
# S31 IDF build with bootloader at 0x2000 and factory app at 0x10000.
# Usage: dev/check_esp_s31_exit.sh IDF_BUILD_DIR [APP_BIN]
# Without APP_BIN, build hello (optional LLGO_BIN override). No serial I/O.
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
	echo "usage: $0 IDF_BUILD_DIR [APP_BIN]" >&2
	exit 2
fi
idf="$(cd "$1" && pwd)"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/llgo-s31-exit.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
boot="$idf/bootloader/bootloader.bin"
part="$idf/partition_table/partition-table.bin"

for file in "$boot" "$part"; do
	if [[ ! -s "$file" ]]; then
		echo "missing S31 boot fixture: $file" >&2
		exit 2
	fi
done
for tool in esptool esp-emu; do
	command -v "$tool" >/dev/null || { echo "missing $tool" >&2; exit 2; }
done

app="${2:-$tmp/app.bin}"
if [[ $# == 1 ]]; then
	llgo="${LLGO_BIN:-$tmp/llgo}"
	if [[ -z "${LLGO_BIN:-}" ]]; then
		(cd "$root" && env -u LLGO_ROOT go build -o "$llgo" ./cmd/llgo)
	fi
	(cd "$root/_demo/esp-hello-dev" && env LLGO_ROOT="$root" "$llgo" build \
		-force-esp-clang -target=esp32s31-flash -obin -o "$app" .)
fi
esptool --chip esp32s31 merge-bin -o "$tmp/flash.bin" \
	0x2000 "$boot" 0x8000 "$part" 0x10000 "$app"

# Do not stop at the first hello: the regression occurs after main returns.
log="$tmp/emu.log"
rc=0
esp-emu --chip esp32s31 --firmware "$tmp/flash.bin" --console usb-jtag \
	--timeout 3s </dev/null >"$log" 2>&1 || rc=$?
if [[ "$rc" != 0 || "$(grep -Fc 'hello esp baremetal' "$log" || true)" != 1 ]] ||
	! grep -Fq 'Timeout reached' "$log" || grep -Eiq 'ebreak|lockup' "$log" ||
	[[ "$(grep -Fc 'SPI_FAST_FLASH_BOOT' "$log" || true)" != 1 ]]; then
	cat "$log" >&2
	echo 'FAIL: S31 must print hello once and stay parked after main returns' >&2
	exit 1
fi
echo 'PASS: S31 printed hello once and stayed parked through the observation window'

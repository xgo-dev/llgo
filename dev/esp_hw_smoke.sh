#!/usr/bin/env bash
# Optional real-board smoke test for the ESP bare-metal support in the llgo
# dev tree. Not part of dev/check_esp_dev.sh: it needs a board on a serial
# port and flashes its flash.
#
# What it does: builds _demo/esp-hello-dev for the flash target, writes the
# app image with esptool, then opens the serial port and asserts the console
# prints "hello esp baremetal".
#
# Usage:
#   dev/esp_hw_smoke.sh [options]
#     --port DEV       serial port (default: /dev/cu.usbmodem1201, ESP32-C3)
#     --target NAME    llgo target (default: esp32c3-flash-basic)
#     --chip NAME      esptool chip (default: esp32c3)
#     --offset ADDR    flash offset of the app image (default: 0x10000)
#     --demo NAME      demo under _demo/ (default: esp-hello-dev)
#     --expect TEXT    console substring to wait for (default: hello esp baremetal)
#     --timeout SEC    seconds to wait for TEXT (default: 20)
#     --no-flash       skip the esptool step and only monitor the port
#     -h | --help
#
# Environment:
#   LLGO_BIN=path    llgo compiler (default: ${TMPDIR:-/tmp}/llgo-esp-gate-dev,
#                    built from this tree when missing)
#   ESPTOOL=path     esptool executable (default: esptool in PATH or
#                    ~/.local/bin/esptool)
#
# Notes:
# - esp32c3-flash-basic is an app image behind the ESP-IDF 2nd-stage
#   bootloader: it goes at 0x10000, not 0x0.
# - The ESP32-C3 USB-Serial/JTAG treats DTR/RTS asserted at open as a
#   download-mode request, so the monitor pulls both low before opening the
#   port (pyserial, like the old branch's monitor.py).
set -euo pipefail

unset LLGO_ROOT || true

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

port="/dev/cu.usbmodem1201"
target="esp32c3-flash-basic"
chip="esp32c3"
offset="0x10000"
demo="esp-hello-dev"
expect="hello esp baremetal"
timeout=20
no_flash=0

usage() {
	awk 'NR == 1 { next } /^set -euo pipefail/ { exit } { sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
}

while [[ $# -gt 0 ]]; do
	case "$1" in
	--port) port="$2"; shift 2 ;;
	--target) target="$2"; shift 2 ;;
	--chip) chip="$2"; shift 2 ;;
	--offset) offset="$2"; shift 2 ;;
	--demo) demo="$2"; shift 2 ;;
	--expect) expect="$2"; shift 2 ;;
	--timeout) timeout="$2"; shift 2 ;;
	--no-flash) no_flash=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*)
		echo "error: unknown option: $1" >&2
		usage >&2
		exit 2
		;;
	esac
done

if [[ ! -e "$port" ]]; then
	echo "error: serial port not found: $port" >&2
	exit 2
fi
if [[ ! -d "$root/_demo/$demo" ]]; then
	echo "error: no such demo: _demo/$demo" >&2
	exit 2
fi

tmp="$(mktemp -d "${TMPDIR:-/tmp}/llgo-hw-smoke-XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
log="$tmp/serial.log"

if [[ "$no_flash" != 1 ]]; then
	llgo_bin="${LLGO_BIN:-${TMPDIR:-/tmp}/llgo-esp-gate-dev}"
	if [[ -z "${LLGO_BIN:-}" || ! -x "$llgo_bin" ]]; then
		echo "== building llgo compiler -> $llgo_bin"
		go build -o "$llgo_bin" ./cmd/llgo
	fi
	if [[ ! -x "$llgo_bin" ]]; then
		echo "error: llgo binary is not executable: $llgo_bin" >&2
		exit 2
	fi

	esptool_bin="${ESPTOOL:-}"
	if [[ -z "$esptool_bin" ]]; then
		esptool_bin="$(command -v esptool || command -v esptool.py || true)"
	fi
	if [[ -z "$esptool_bin" && -x "$HOME/.local/bin/esptool" ]]; then
		esptool_bin="$HOME/.local/bin/esptool"
	fi
	if [[ -z "$esptool_bin" || ! -x "$esptool_bin" ]]; then
		echo "error: esptool not found (set ESPTOOL=/path/to/esptool)" >&2
		exit 2
	fi

	bin="$tmp/$demo-$target.bin"

	echo "== build _demo/$demo for $target"
	(cd "$root/_demo/$demo" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -obin -o "$bin" .)
	if [[ ! -s "$bin" ]]; then
		echo "error: build produced no image: $bin" >&2
		exit 1
	fi
	echo "   image: $bin ($(wc -c < "$bin" | tr -d ' ') bytes)"

	echo "== flash $chip @ $offset on $port"
	"$esptool_bin" --chip "$chip" --port "$port" --connect-attempts 2 \
		write_flash "$offset" "$bin"
fi

echo "== monitor $port (waiting up to ${timeout}s for: $expect)"
mon_rc=0
python3 - "$port" "$timeout" "$expect" >"$log" 2>&1 <<'EOF' || mon_rc=$?
import sys, time
import serial

port, timeout, expect = sys.argv[1], float(sys.argv[2]), sys.argv[3]
s = serial.serial_for_url(port, 115200, timeout=0.2, do_not_open=True)
# Pull DTR/RTS low before opening: on the ESP32-C3 USB-Serial/JTAG an
# asserted pair at open is taken as a download-mode request.
s.dtr = False
s.rts = False
s.open()
start = time.time()
buf = b""
try:
    while time.time() - start < timeout:
        d = s.read(4096)
        if not d:
            continue
        buf += d
        sys.stdout.write(d.decode(errors="replace"))
        sys.stdout.flush()
        if expect.encode() in buf:
            sys.exit(0)
finally:
    s.close()
sys.exit(1)
EOF
cat "$log"

if [[ "$mon_rc" == 0 ]]; then
	echo "PASS: console printed \"$expect\""
	exit 0
fi
echo "FAIL: console did not print \"$expect\" within ${timeout}s" >&2
exit 1

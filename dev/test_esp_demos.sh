#!/usr/bin/env bash
# Build-only regression gate for the _demo/esp-* firmware programs.
#
# Every demo links a different slice of the baremetal pkg/esp backends for
# its chip profile, so a missing C symbol, a build-tag hole or a target-flag
# drift fails here without touching a board. Nothing is written into the
# source tree; images go to a scratch directory.
#
# Usage:
#   dev/test_esp_demos.sh              # build every demo
#   dev/test_esp_demos.sh NAME...      # build the named demos only
#   dev/test_esp_demos.sh --list       # print NAME:TARGET pairs
#
# A demo whose closed-source ESP-IDF blob archives have not been extracted
# into pkg/esp/internal/blobs (they are not tracked in git) is reported as
# SKIP. Set ESP_DEMOS_REQUIRE_BLOBS=1 to turn those skips into failures.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# name:target — the S31 BT/wifi demos link the IDF v6.1.1 blobs, whose
# objects carry the single-float ABI, so they build for the -f profile;
# plain esp32s31/esp32s31-flash are soft-float and cannot link them.
demos=(
	esp-bt-s31:esp32s31-f-flash
	esp-bt-spp-client:esp32s31-f-flash
	esp-bt-spp-server:esp32s31-f-flash
	esp-bt-a2dp-src:esp32s31-f-flash
	esp-bt-a2dpsink:esp32s31-f-flash
	esp-bt-a2dp-battery:esp32s31-f-flash
	esp-wifi-bt-coex:esp32s31-f-flash
	esp-softap-s31:esp32s31-f-flash
	esp-espnow-s31:esp32s31-f-flash
	esp-baremetal-periph:esp32s31
	esp-periph-s31:esp32s31-flash
	esp-sleep-s31:esp32s31-flash
	esp-fs-s31:esp32s31-flash
	esp-twai-s31:esp32s31-flash
	esp-ota-s31:esp32s31-f-flash
	esp-lpcore-s31:esp32s31-flash
	esp-sleep-c3:esp32c3-flash
	esp-init-smoke:esp32s31
	esp-wifi-c3:esp32c3-flash
	esp-apclient-c3:esp32c3-flash
	esp-softap-c3:esp32c3-flash
	esp-ble-c3:esp32c3-flash
	esp-coex-c3:esp32c3-flash
	esp-espnow-c3:esp32c3-flash
	esp-espnow-c3-peer:esp32c3-flash
	esp-tls-c3:esp32c3-flash
	esp-nvs-c3:esp32c3-flash
	esp-temp-c3:esp32c3-flash
	esp-periph-c3:esp32c3-flash
	esp-hello-s3:esp32s3
	esp-dac-s3:esp32s3
	esp-lcd-s3:esp32s3
	esp-camera-s3:esp32s3
	esp-chipinfo-s3:esp32s3
	esp-usbhost-s3:esp32s3
	esp-periph-s3:esp32s3
	esp-wifi-s3:esp32s3-psram
	esp-coex-s3:esp32s3-psram
	esp-wifips-s3:esp32s3-psram
	esp-tls-s3:esp32s3-psram
	esp-ble-s3:esp32s3-psram
	esp-net-s3:esp32s3-psram
)

if [[ "${1:-}" == "--list" ]]; then
	printf '%s\n' "${demos[@]}"
	exit 0
fi

selected=("$@")
if ((${#selected[@]} > 0)); then
	for name in "${selected[@]}"; do
		found=false
		for entry in "${demos[@]}"; do
			if [[ "${entry%%:*}" == "$name" ]]; then
				found=true
				break
			fi
		done
		if [[ "$found" != true ]]; then
			echo "error: unknown esp demo: $name (use --list)" >&2
			exit 2
		fi
	done
fi

is_selected() {
	local name=$1 sel
	if ((${#selected[@]} == 0)); then
		return 0
	fi
	for sel in "${selected[@]}"; do
		if [[ "$sel" == "$name" ]]; then
			return 0
		fi
	done
	return 1
}

out="$(mktemp -d "${TMPDIR:-/tmp}/esp-demos.XXXXXX")"
trap 'rm -rf "$out"' EXIT

built=0
skipped=0
failed=0

for entry in "${demos[@]}"; do
	name="${entry%%:*}"
	target="${entry#*:}"
	is_selected "$name" || continue

	log="$out/$name.log"
	if (cd "$root/_demo/$name" && "$root/dev/llgo.sh" build \
		-target "$target" -goroutine-stack-size 8192 -obin \
		-o "$out/$name" .) >"$log" 2>&1; then
		echo "PASS $name ($target)"
		built=$((built + 1))
	elif grep -qE 'cannot open .*/blobs/.*\.a: No such file or directory' "$log" &&
		[[ "${ESP_DEMOS_REQUIRE_BLOBS:-0}" != 1 ]]; then
		echo "SKIP $name ($target): ESP-IDF blob archive not extracted"
		skipped=$((skipped + 1))
	else
		echo "FAIL $name ($target)"
		tail -n 20 "$log" | sed 's/^/  /'
		failed=$((failed + 1))
	fi
done

echo "esp demos: $built built, $skipped skipped, $failed failed"
if ((failed > 0)); then
	exit 1
fi

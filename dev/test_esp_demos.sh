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

# Entry format: dir:target[:tags]. The optional tags field passes -tags to
# llgo build and gives the entry the display name dir-tags, so one directory
# can list several build variants (e.g. esp-stdlib-c3[:crypto|:net]).
# The S31 BT/wifi demos link the IDF v6.1.1 blobs, whose
# objects carry the single-float ABI, so they build for the -f profile;
# plain esp32s31/esp32s31-flash are soft-float and cannot link them.
demos=(
	esp-bt-s31:esp32s31-f-flash
	esp-bt-hfp-s31:esp32s31-f-flash
	esp-bt-spp-client:esp32s31-f-flash
	esp-bt-spp-server:esp32s31-f-flash
	esp-bt-a2dp-src:esp32s31-f-flash
	esp-bt-a2dpsink:esp32s31-f-flash
	esp-bt-a2dp-battery:esp32s31-f-flash
	esp-wifi-bt-coex:esp32s31-f-flash
	esp-softap-s31:esp32s31-f-flash
	esp-wifi-pool-s31:esp32s31-f-flash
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
	esp-stdlib-c3:esp32c3-flash
	esp-stdlib-c3:esp32c3-flash:crypto
	esp-stdlib-c3:esp32c3-flash:net
	esp-apclient-c3:esp32c3-flash
	esp-softap-c3:esp32c3-flash
	esp-ble-c3:esp32c3-flash
	esp-coex-c3:esp32c3-flash
	esp-apsta-c3:esp32c3-flash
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
	esp-http-s3:esp32s3-psram
	esp-http-c3:esp32c3-flash:wifiarena48k
	esp-fiberpool-c3:esp32c3-flash
	esp-sdcard-s3:esp32s3
)

if [[ "${1:-}" == "--list" ]]; then
	printf '%s\n' "${demos[@]}"
	exit 0
fi

# Entry format: dir:target[:tags].  The optional third field passes -tags to
# llgo build; such an entry gets the display name dir-tags (e.g.
# esp-stdlib-c3-net) so several build variants of one directory can be listed.
entry_name() {
	local entry=$1 rest tags
	rest="${entry#*:}"
	if [[ "$rest" == *:* ]]; then
		tags="${rest#*:}"
		echo "${entry%%:*}-$tags"
	else
		echo "${entry%%:*}"
	fi
}

selected=("$@")
if ((${#selected[@]} > 0)); then
	for name in "${selected[@]}"; do
		found=false
		for entry in "${demos[@]}"; do
			if [[ "$(entry_name "$entry")" == "$name" ]]; then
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

# Per-demo goroutine stack size (default 8192). The C3 flash demos need a
# 12 KiB main slot plus eleven 6 KiB singles to fit the 80 KiB fiber arena:
# at 8 KiB the arena holds only nine slots. Keep this a case instead of an
# associative array: macOS's /bin/bash is 3.2 and has no `declare -A`.
demo_stack_size() {
	case "$1" in
	esp-http-c3*|esp-apsta-c3*|esp-fiberpool-c3*) echo 6144 ;;
	*) echo 8192 ;;
	esac
}

out="$(mktemp -d "${TMPDIR:-/tmp}/esp-demos.XXXXXX")"
trap 'rm -rf "$out"' EXIT

# The DROM table check reads the finished image; build the checker once so
# each demo build only pays for the scan.
dromcheck=""
if (cd "$root" && go build -o "$out/dromcheck" ./dev/dromcheck) 2>/dev/null; then
	dromcheck="$out/dromcheck"
fi

built=0
skipped=0
failed=0

for entry in "${demos[@]}"; do
	dir="${entry%%:*}"
	rest="${entry#*:}"
	target="${rest%%:*}"
	tags=""
	[[ "$rest" == *:* ]] && tags="${rest#*:}"
	name="$(entry_name "$entry")"
	is_selected "$name" || continue
	label="$target${tags:+, tags=$tags}"

	log="$out/$name.log"
	extra=()
	[[ -n "$tags" ]] && extra+=(-tags "$tags")
	stack="$(demo_stack_size "$name")"
	if (cd "$root/_demo/$dir" && "$root/dev/llgo.sh" build \
		-target "$target" -goroutine-stack-size "$stack" "${extra[@]}" -obin \
		-o "$out/$name" .) >"$log" 2>&1; then
		# The Xtensa -bool workaround is not a feature the ARM target machine
		# that runs the in-process LLVM pass pipeline knows; if it is stamped
		# before that pipeline every function warns.  Treat the warning as a
		# build failure so a regression cannot hide in the log.
		if grep -q "not a recognized feature" "$log"; then
			echo "FAIL $name ($label): target-features warning in build log"
			grep -m 3 "not a recognized feature" "$log" | sed 's/^/  /'
			failed=$((failed + 1))
			continue
		fi
		# The ESP32-S3 and ESP32-C3 flash profiles route the allow-listed Go
		# tables into the DROM window: verify in the image that the section
		# stayed read-only and that no pointer table was moved there.
		if [[ -n "$dromcheck" && ( "$target" == esp32s3 || "$target" == esp32c3-flash ) ]]; then
			if ! "$dromcheck" "$out/$name.elf" >>"$log" 2>&1; then
				echo "FAIL $name ($label): DROM table check"
				grep "FAIL" "$log" | head -5 | sed 's/^/  /'
				failed=$((failed + 1))
				continue
			fi
		fi
		echo "PASS $name ($label)"
		built=$((built + 1))
	elif grep -qE 'cannot open .*/blobs/.*\.a: No such file or directory' "$log" &&
		[[ "${ESP_DEMOS_REQUIRE_BLOBS:-0}" != 1 ]]; then
		echo "SKIP $name ($label): ESP-IDF blob archive not extracted"
		skipped=$((skipped + 1))
	else
		echo "FAIL $name ($label)"
		tail -n 20 "$log" | sed 's/^/  /'
		failed=$((failed + 1))
	fi
done

echo "esp demos: $built built, $skipped skipped, $failed failed"
if ((failed > 0)); then
	exit 1
fi

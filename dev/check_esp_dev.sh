#!/usr/bin/env bash
# Quality gates for the ESP bare-metal support in the llgo dev tree.
#
# Host side (quick mode and the first half of the full run):
#   - `go vet ./pkg/esp/...` and the Go coverage-gated unit tests
#     (`go test -cover ./pkg/esp/...`, every package with statements must be
#     >= 90%),
#   - a coverage table for the compiler/runtime packages the ESP work touches
#     (`./target/...`, `./internal/dag/...`, `./internal/linker/...`,
#     `./internal/firmware/...`, `./internal/crosscompile/...`,
#     `./internal/runtime/overlay/...`, `./internal/plan9asm/...`); their
#     coverage is listed, not gated, since they are mostly shared upstream
#     code,
#   - the register-table cross-check (`pkg/esp/internal/regscheck`): every Go
#     `*_regs_esp32*.go` constant that names an ESP-IDF SOC register or field
#     is compared with the ESP-IDF headers; skipped when no IDF tree is found
#     (set ESP_REQUIRE_REGSCHECK=1 to make that a failure),
#   - the C source coverage gate (`pkg/esp/internal/ccov`): host harnesses
#     built with clang `-fprofile-instr-generate -fcoverage-mapping` and
#     measured with llvm-cov (>= 90% line coverage per measured C file; owned
#     C files without a host path are listed with a reason in the ccov
#     manifest).
#
# The full run adds the chip-tagged host test sweeps (`-tags esp32c3`,
# `-tags esp32s3` and `-tags esp32s31`, all coverage-gated),
# an llgo build matrix of `_demo/esp-hello-dev` and `_demo/esp-periph-dev`
# (gpio + i2c + spi + uart plus link probes for wdt/twai/lpcore/core1/fs/nvs/sdcard/usbhost/lcd/camera/sleep/pm)
# across the ESP32-C3/S3/S31 targets, plus net/tls/sntp/ws, perf, opus,
# wakenet, audio, voice-loop/voice-net, stdlib net/http (`esp-http-dev`),
# BLE, Wi-Fi+BLE, sleep, SoftAP/APSTA and ESP-NOW probes (the matrix
# currently has 73 build combinations), the
# ESP32-S3 emulator Wi-Fi loop (scan/assoc/DHCP/TCP/UDP/TLS/WS against local
# host services), and the emulator checks: a hello smoke (esp32c3-emu by
# default) and an optional ESP32-S31 main-return regression with an IDF boot
# fixture.
#
# Usage:
#   dev/check_esp_dev.sh            # full check
#   dev/check_esp_dev.sh --quick    # host vet + Go/C coverage gates
#   dev/check_esp_dev.sh --no-emu   # full check, skip the emulator smoke
#   dev/check_esp_dev.sh --no-demos # full check, skip the llgo build matrix
#   dev/check_esp_dev.sh --help
#
# Environment:
#   LLGO_BIN=path           llgo compiler for the build matrix and the emu
#                           smoke; when unset one is built from this tree into
#                           ${TMPDIR:-/tmp}/llgo-esp-gate-dev
#   ESP_COVER_MIN=90        Go coverage gate percentage (pkg/esp packages)
#   ESP_REQUIRE_C_COV=1     fail instead of skip when clang/llvm-cov is missing
#   ESP_REQUIRE_REGSCHECK=1 fail instead of skip when no ESP-IDF tree is found
#   ESP_IDF_DIR=path        ESP-IDF tree for regscheck (default: ~/esp/idf-v611)
#   ESP_EMU_TARGET=...      target used for the hello smoke (esp32c3-emu)
#   ESP_S31_EMU_IDF_BUILD=path  S31 IDF build with bootloader at 0x2000 and a
#                             factory app at 0x10000; unset skips S31 emu
#
# Real-board smoke is a separate, optional script: dev/esp_hw_smoke.sh
# (build + flash _demo/esp-hello-dev to a board and assert the console).
#
# The build matrix needs network/cache access for the crosscompile SDK
# (newlib + compiler-rt bundles); once the cache is warm it is offline.
set -euo pipefail

# The shell may carry LLGO_ROOT for another checkout (it points the dev llgo
# binary at a stale runtime tree); the gates manage it explicitly.
unset LLGO_ROOT || true

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

cover_min="${ESP_COVER_MIN:-90}"
quick=0
no_emu=0
no_demos=0

usage() {
	awk 'NR == 1 { next } /^set -euo pipefail/ { exit } { sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
}

for arg in "$@"; do
	case "$arg" in
	--quick) quick=1 ;;
	--no-emu) no_emu=1 ;;
	--no-demos) no_demos=1 ;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "error: unknown option: $arg" >&2
		usage >&2
		exit 2
		;;
	esac
done

if [[ "$quick" == 1 ]]; then
	no_emu=1
	no_demos=1
fi

# The package test sweeps below include pkg/esp/internal/ccov; skip the C
# harnesses there so they run once, in the dedicated step.
export ESP_SKIP_C_COV=1

fail=0
tmp="$(mktemp -d "${TMPDIR:-/tmp}/esp-dev-check.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT

# host_tests LABEL TAGS GATE [PKGS...]
# Runs `go test -cover` over ./pkg/esp/... (or PKGS when given, with TAGS
# when set), prints one line per package with its measured coverage, and
# fails (returns 1) when a test failed or, with GATE=1, when a package with
# statements is below cover_min.
host_tests() {
	local label=$1 tags=$2 gate=$3
	shift 3
	local -a pkgs=("$@")
	if [[ ${#pkgs[@]} -eq 0 ]]; then
		pkgs=(./pkg/esp/...)
	fi
	local log="$tmp/$label.log"
	local -a args=(-count=1 -cover)
	if [[ -n "$tags" ]]; then
		args+=(-tags "$tags")
	fi
	local test_rc=0
	go test "${args[@]}" "${pkgs[@]}" >"$log" 2>&1 || test_rc=$?

	local cov_rc=0
	awk -v gate="$gate" -v label="$label" -v min="$cover_min" '
		function cov_pct(line,    n, a, i, tok) {
			n = split(line, a, /[ \t]+/)
			for (i = 1; i < n; i++) {
				if (a[i] == "coverage:") {
					tok = a[i + 1]
					sub(/%$/, "", tok)
					if (tok ~ /^[0-9]+(\.[0-9]+)?$/) return tok
					return "na"
				}
			}
			return "none"
		}
		BEGIN { measured = 0; low = 0; failed = 0 }
		$1 == "ok" && $2 ~ /^github\.com\// {
			pct = cov_pct($0)
			if (pct == "na") {
				printf "%-72s %8s  %s\n", $2, "-", "no statements"
				next
			}
			if (pct == "none") {
				printf "%-72s %8s  %s\n", $2, "?", "NO COVERAGE LINE"
				failed++
				next
			}
			verdict = "ok"
			if (pct + 0 < min + 0) {
				if (gate == 1) {
					verdict = "BELOW " min "% <-- FAIL"
				} else {
					verdict = "below " min "% (info)"
				}
				low++
			}
			measured++
			printf "%-72s %7s%%  %s\n", $2, pct, verdict
		}
		$1 == "FAIL" && $2 ~ /^github\.com\// {
			printf "%-72s %8s  %s\n", $2, "-", "TEST FAILED"
			failed++
		}
		END {
			printf "%s: %d packages measured, %d below %s%%%s\n", label, measured, low, min, (gate == 1 && low > 0 ? "  <-- GATE FAILED" : "")
			if (gate == 1 && low > 0) exit 3
			if (failed > 0) exit 4
		}
	' "$log" || cov_rc=$?

	if [[ "$test_rc" != 0 || "$cov_rc" != 0 ]]; then
		if [[ "$test_rc" != 0 ]]; then
			echo "--- $label: go test exited $test_rc; failure lines:"
			grep -E '^(--- FAIL|FAIL|panic:|.*\.go:[0-9]+:)' "$log" | head -40 | sed 's/^/  /' || true
		fi
		return 1
	fi
	return 0
}

enum_llgo_bin() {
	if [[ -n "${llgo_bin:-}" ]]; then
		return 0
	fi
	llgo_bin="${LLGO_BIN:-${TMPDIR:-/tmp}/llgo-esp-gate-dev}"
	if [[ -z "${LLGO_BIN:-}" ]]; then
		echo "building llgo compiler -> $llgo_bin"
		if ! go build -o "$llgo_bin" ./cmd/llgo; then
			echo "FAIL could not build llgo compiler"
			exit 1
		fi
	fi
	if [[ ! -x "$llgo_bin" ]]; then
		echo "error: llgo binary is not executable: $llgo_bin" >&2
		exit 2
	fi
}

echo "== go vet (host)"
if ! go vet ./pkg/esp/... ./target/...; then
	echo "VET FAILED"
	fail=1
fi

echo
echo "== register tables vs ESP-IDF SOC headers (regscheck)"
regs_rc=0
regs_out="$(go run ./pkg/esp/internal/regscheck 2>&1)" || regs_rc=$?
printf '%s\n' "$regs_out"
if [[ "$regs_rc" != 0 ]]; then
	echo "REGSCHECK FAILED"
	fail=1
elif [[ "$regs_out" == *"no ESP-IDF tree found"* ]]; then
	echo "SKIP regscheck: no ESP-IDF tree (set ESP_IDF_DIR or pass an IDF tree in ~/esp/idf-v611)"
	if [[ "${ESP_REQUIRE_REGSCHECK:-0}" == 1 ]]; then
		echo "FAIL regscheck: ESP_REQUIRE_REGSCHECK=1"
		fail=1
	fi
fi

echo
echo "== host unit tests + coverage gate (>= ${cover_min}%)"
if ! host_tests host "" 1; then
	fail=1
fi

echo
echo "== touched compiler/runtime packages (coverage listed, not gated)"
if ! host_tests touched "" 0 ./target/... ./internal/dag/... ./internal/linker/... ./internal/firmware/... ./internal/crosscompile/... ./internal/runtime/overlay/... ./internal/plan9asm/...; then
	fail=1
fi

echo
echo "== C source coverage (clang source-based, >= 90% per measured file)"
if ! ESP_SKIP_C_COV=0 ESP_REQUIRE_C_COV=1 go test -count=1 -v ./pkg/esp/internal/ccov/ -run '^(TestCCoverage|TestCScope)$'; then
	echo "C COVERAGE FAILED"
	fail=1
fi

if [[ "$quick" != 1 ]]; then
	echo
	echo "== esp32c3-tagged host tests (coverage gated)"
	if ! go vet -tags esp32c3 ./pkg/esp/...; then
		echo "VET (esp32c3 tags) FAILED"
		fail=1
	fi
	if ! host_tests esp32c3 esp32c3 1; then
		echo "TEST (esp32c3 tags) FAILED"
		fail=1
	fi

	echo
	echo "== esp32s3-tagged host tests (coverage gated)"
	if ! go vet -tags esp32s3 ./pkg/esp/...; then
		echo "VET (esp32s3 tags) FAILED"
		fail=1
	fi
	if ! host_tests esp32s3 esp32s3 1; then
		echo "TEST (esp32s3 tags) FAILED"
		fail=1
	fi

	echo
	echo "== esp32s31-tagged host tests (coverage gated)"
	if ! go vet -tags esp32s31 ./pkg/esp/...; then
		echo "VET (esp32s31 tags) FAILED"
		fail=1
	fi
	if ! host_tests esp32s31 esp32s31 1; then
		echo "TEST (esp32s31 tags) FAILED"
		fail=1
	fi

	s31_idf_build="${ESP_S31_EMU_IDF_BUILD:-}"
	s31_app="$tmp/esp-hello-dev-esp32s31-flash.bin"
	s31_build_failed=0
	if [[ "$no_demos" != 1 ]]; then
		echo
		echo "== llgo build matrix (esp-hello-dev + esp-periph-dev, c3/s3/s31)"
		enum_llgo_bin
		build_targets="esp32c3-basic esp32c3-emu esp32c3-flash-basic esp32c3-flash esp32s3 esp32s3-psram esp32s31-flash esp32s31-basic"
		for demo in esp-hello-dev esp-periph-dev; do
			for target in $build_targets; do
				# SRAM-only C3 profiles reserve 128 KiB of DRAM for the default GC
				# heap (the emulator probes need that window); the large
				# periph-dev image only fits the XIP flash-basic/flash profiles.
				if [[ "$demo" == esp-periph-dev && ( "$target" == esp32c3-basic || "$target" == esp32c3-emu ) ]]; then
					continue
				fi
				log="$tmp/build-$demo-$target.log"
				output=( -o "$tmp/$demo-$target.elf" )
				if [[ "$no_emu" == 0 && -n "$s31_idf_build" && "$demo/$target" == esp-hello-dev/esp32s31-flash ]]; then
					output=( -obin -o "$s31_app" )
				fi
				if (cd "$root/_demo/$demo" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" "${output[@]}" .) >"$log" 2>&1; then
					echo "PASS build $demo ($target)"
				else
					if [[ "${output[0]}" == -obin ]]; then
						s31_build_failed=1
					fi
					echo "FAIL build $demo ($target)"
					tail -n 20 "$log" | sed 's/^/  /'
					fail=1
				fi
			done
		done
		for target in esp32c3-flash-basic esp32s31-f-flash; do
			log="$tmp/build-esp-tls-dev-$target.log"
			if (cd "$root/_demo/esp-tls-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -o "$tmp/esp-tls-dev-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-tls-dev ($target)"
			else
				echo "FAIL build esp-tls-dev ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		for demo in esp-net-c3 esp-tls-c3 esp-sntp-c3 esp-ws-c3; do
			log="$tmp/build-$demo-esp32s31-f-flash.log"
			tag_args=()
			if [[ -f "$root/_demo/$demo/creds_local.go" ]]; then
				tag_args=(-tags creds_local)
			fi
			if (cd "$root/_demo/$demo" && env LLGO_ROOT="$root" "$llgo_bin" build "${tag_args[@]}" -force-esp-clang -target=esp32s31-f-flash -o "$tmp/$demo-esp32s31-f-flash.elf" .) >"$log" 2>&1; then
				echo "PASS build $demo (esp32s31-f-flash)"
			else
				echo "FAIL build $demo (esp32s31-f-flash)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		for target in esp32c3-flash-basic esp32s3 esp32s31-flash; do
			log="$tmp/build-esp-perf-dev-$target.log"
			if (cd "$root/_demo/esp-perf-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -goroutine-stack-size 8192 -o "$tmp/esp-perf-dev-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-perf-dev ($target)"
			else
				echo "FAIL build esp-perf-dev ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		for target in esp32c3-flash-basic esp32s3 esp32s31-flash; do
			log="$tmp/build-esp-opus-dev-$target.log"
			if (cd "$root/_demo/esp-opus-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -o "$tmp/esp-opus-dev-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-opus-dev ($target)"
			else
				echo "FAIL build esp-opus-dev ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		for target in esp32s3 esp32s3-psram; do
			log="$tmp/build-esp-ble-s3-$target.log"
			if (cd "$root/_demo/esp-ble-s3" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -o "$tmp/esp-ble-s3-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-ble-s3 ($target)"
			else
				echo "FAIL build esp-ble-s3 ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		log="$tmp/build-esp-ble-pm-s3.log"
		if (cd "$root/_demo/esp-ble-pm-s3" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s3 -o "$tmp/esp-ble-pm-s3.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-ble-pm-s3 (esp32s3)"
		else
			echo "FAIL build esp-ble-pm-s3 (esp32s3)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		for target in esp32s3 esp32s3-psram; do
			log="$tmp/build-esp-wifi-ble-s3-$target.log"
			if (cd "$root/_demo/esp-wifi-ble-s3" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -goroutine-stack-size 8192 -o "$tmp/esp-wifi-ble-s3-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-wifi-ble-s3 ($target)"
			else
				echo "FAIL build esp-wifi-ble-s3 ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		log="$tmp/build-esp-ble-pair-periph.log"
		if (cd "$root/_demo/esp-ble-pair" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s3 -o "$tmp/esp-ble-pair-periph.elf" ./periph) >"$log" 2>&1; then
			echo "PASS build esp-ble-pair (periph, esp32s3)"
		else
			echo "FAIL build esp-ble-pair (periph, esp32s3)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		log="$tmp/build-esp-ble-pair-central.log"
		if (cd "$root/_demo/esp-ble-pair" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32c3-flash-basic -o "$tmp/esp-ble-pair-central.elf" ./central) >"$log" 2>&1; then
			echo "PASS build esp-ble-pair (central, esp32c3-flash-basic)"
		else
			echo "FAIL build esp-ble-pair (central, esp32c3-flash-basic)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		for role in periph central; do
			log="$tmp/build-esp-ble-pair-$role-s31.log"
			if (cd "$root/_demo/esp-ble-pair" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s31-f-flash-radio -o "$tmp/esp-ble-pair-$role-s31.elf" ./$role) >"$log" 2>&1; then
				echo "PASS build esp-ble-pair ($role, esp32s31-f-flash-radio)"
			else
				echo "FAIL build esp-ble-pair ($role, esp32s31-f-flash-radio)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		log="$tmp/build-esp-sleep-s31.log"
		if (cd "$root/_demo/esp-sleep-s31" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s31-flash -o "$tmp/esp-sleep-s31.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-sleep-s31 (esp32s31-flash)"
		else
			echo "FAIL build esp-sleep-s31 (esp32s31-flash)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		for target in esp32s31-f-flash esp32s3-psram esp32s3-psram-flash; do
			log="$tmp/build-esp-wakenet-dev-$target.log"
			if (cd "$root/_demo/esp-wakenet-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -o "$tmp/esp-wakenet-dev-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-wakenet-dev ($target)"
			else
				echo "FAIL build esp-wakenet-dev ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		for target in esp32c3-flash-basic esp32s3 esp32s31-flash; do
			log="$tmp/build-esp-audio-s31-$target.log"
			if (cd "$root/_demo/esp-audio-s31" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -o "$tmp/esp-audio-s31-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build esp-audio-s31 ($target)"
			else
				echo "FAIL build esp-audio-s31 ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		log="$tmp/build-esp-audio-loop-s31.log"
		if (cd "$root/_demo/esp-audio-loop-s31" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s31-flash -o "$tmp/esp-audio-loop-s31.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-audio-loop-s31 (esp32s31-flash)"
		else
			echo "FAIL build esp-audio-loop-s31 (esp32s31-flash)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		log="$tmp/build-esp-voice-loop-s31.log"
		if (cd "$root/_demo/esp-voice-loop-s31" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s31-f-flash -o "$tmp/esp-voice-loop-s31.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-voice-loop-s31 (esp32s31-f-flash)"
		else
			echo "FAIL build esp-voice-loop-s31 (esp32s31-f-flash)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		log="$tmp/build-esp-softap-s31.log"
		if (cd "$root/_demo/esp-softap-s31" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s31-f-flash -o "$tmp/esp-softap-s31.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-softap-s31 (esp32s31-f-flash)"
		else
			echo "FAIL build esp-softap-s31 (esp32s31-f-flash)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		for apsta in 0 1; do
			label="esp-softap-s3"
			args=()
			if [[ "$apsta" == 1 ]]; then
				label="esp-softap-s3-apsta"
				args=(-tags apsta)
			fi
			log="$tmp/build-$label.log"
			if (cd "$root/_demo/esp-softap-s3" && env LLGO_ROOT="$root" "$llgo_bin" build "${args[@]}" -force-esp-clang -target=esp32s3 -o "$tmp/$label.elf" .) >"$log" 2>&1; then
				echo "PASS build $label (esp32s3)"
			else
				echo "FAIL build $label (esp32s3)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		log="$tmp/build-esp-http-dev.log"
		http_c3_tags="nethttpomithttp2,wifiarena48k"
		http_s3_tags="nethttpomithttp2"
		http_s31_tags="nethttpomithttp2"
		if [[ -f "$root/_demo/esp-http-dev/creds_local.go" ]]; then
			http_c3_tags="$http_c3_tags,creds_local"
			http_s3_tags="$http_s3_tags,creds_local"
			http_s31_tags="$http_s31_tags,creds_local"
		fi
		if (cd "$root/_demo/esp-http-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32c3-flash-basic -tags "$http_c3_tags" -o "$tmp/esp-http-dev.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-http-dev (esp32c3-flash-basic)"
		else
			echo "FAIL build esp-http-dev (esp32c3-flash-basic)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		log="$tmp/build-esp-http-dev-s3.log"
		if (cd "$root/_demo/esp-http-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s3-psram -tags "$http_s3_tags" -o "$tmp/esp-http-dev-s3.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-http-dev (esp32s3-psram)"
		else
			echo "FAIL build esp-http-dev (esp32s3-psram)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		log="$tmp/build-esp-http-dev-s31.log"
		if (cd "$root/_demo/esp-http-dev" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target=esp32s31-f-flash -tags "$http_s31_tags" -o "$tmp/esp-http-dev-s31.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-http-dev (esp32s31-f-flash)"
		else
			echo "FAIL build esp-http-dev (esp32s31-f-flash)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		for apsta in 0 1; do
			label="esp-softap-c3"
			args=()
			if [[ "$apsta" == 1 ]]; then
				label="esp-softap-c3-apsta"
				args=(-tags apsta)
			fi
			log="$tmp/build-$label.log"
			if (cd "$root/_demo/esp-softap-c3" && env LLGO_ROOT="$root" "$llgo_bin" build "${args[@]}" -force-esp-clang -target=esp32c3-flash-basic -o "$tmp/$label.elf" .) >"$log" 2>&1; then
				echo "PASS build $label (esp32c3-flash-basic)"
			else
				echo "FAIL build $label (esp32c3-flash-basic)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		for target in esp32c3-flash-basic esp32s31-f-flash; do
			log="$tmp/build-espnow-probe-$target.log"
			if (cd "$root/_demo/espnow-probe" && env LLGO_ROOT="$root" "$llgo_bin" build -force-esp-clang -target="$target" -o "$tmp/espnow-probe-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build espnow-probe ($target)"
			else
				echo "FAIL build espnow-probe ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
		log="$tmp/build-esp-voice-net-s31.log"
		vn_tags=()
		if [[ -f "$root/_demo/esp-voice-net-s31/creds_local.go" ]]; then
			vn_tags=(-tags creds_local)
		fi
		if (cd "$root/_demo/esp-voice-net-s31" && env LLGO_ROOT="$root" "$llgo_bin" build "${vn_tags[@]}" -force-esp-clang -target=esp32s31-f-flash-voice -o "$tmp/esp-voice-net-s31.elf" .) >"$log" 2>&1; then
			echo "PASS build esp-voice-net-s31 (esp32s31-f-flash-voice)"
		else
			echo "FAIL build esp-voice-net-s31 (esp32s31-f-flash-voice)"
			tail -n 20 "$log" | sed 's/^/  /'
			fail=1
		fi
		for spec in \
			"esp-wifi-ble-s31 esp32s31-f-flash-radio" \
			"esp-a2dp-sink-s31 esp32s31-f-flash-radio" \
			"esp-wifi-ble-c3 esp32c3-flash-basic" \
			"esp-wifi-dev esp32c3-flash-basic" \
			"esp-wifi-s31 esp32s31-f-flash" \
			"esp-wifi-pm-s31 esp32s31-f-flash" \
			"esp-psram-s31 esp32s31-f-flash" \
			"esp-net-s31 esp32s31-f-flash" \
			"esp-wifi-ip-c3 esp32c3-flash-basic" \
			"esp-wifi-assoc-c3 esp32c3-flash-basic" \
			"esp-callback-c3 esp32c3-emu" \
			"esp-runtime-c3 esp32c3-flash-basic" \
			"esp-vtask-c3 esp32c3-flash-basic" \
			"esp-vtask-isr-c3 esp32c3-flash-basic" \
			"esp-rand-c3 esp32c3-flash-basic" \
			"esp-rand-fail-c3 esp32c3-flash-basic" \
			"esp-entropy-c3 esp32c3-flash-basic" \
			"esp-xatom-probe esp32s3-psram"
		do
			demo=${spec%% *}
			target=${spec##* }
			log="$tmp/build-$demo-$target.log"
			tag_args=()
			if [[ -f "$root/_demo/$demo/creds_local.go" ]]; then
				tag_args=(-tags creds_local)
			fi
			if (cd "$root/_demo/$demo" && env LLGO_ROOT="$root" "$llgo_bin" build "${tag_args[@]}" -force-esp-clang -target="$target" -o "$tmp/$demo-$target.elf" .) >"$log" 2>&1; then
				echo "PASS build $demo ($target)"
			else
				echo "FAIL build $demo ($target)"
				tail -n 20 "$log" | sed 's/^/  /'
				fail=1
			fi
		done
	fi

	if [[ "$no_emu" != 1 ]]; then
		echo
		enum_llgo_bin
		emu_target="${ESP_EMU_TARGET:-esp32c3-emu}"
		echo "== emulator smoke ($emu_target via llgo run -emulator)"
		emu_log="$tmp/emu-smoke.log"
		emu_rc=0
		(cd "$root/_demo/esp-hello-dev" && env LLGO_ROOT="$root" "$llgo_bin" run -force-esp-clang -target="$emu_target" -emulator .) >"$emu_log" 2>&1 || emu_rc=$?
		if [[ "$emu_rc" != 0 ]]; then
			echo "FAIL emu smoke: llgo run exited $emu_rc"
			tail -n 20 "$emu_log" | sed 's/^/  /'
			fail=1
		elif ! grep -q "hello esp baremetal" "$emu_log"; then
			echo "FAIL emu smoke: 'hello esp baremetal' not in emulator output"
			tail -n 20 "$emu_log" | sed 's/^/  /'
			fail=1
		else
			echo "PASS emu smoke ($emu_target): hello esp baremetal"
		fi

		echo
		echo "== emulator GC root probe ($emu_target)"
		probe_log="$tmp/emu-gc-root-probe.log"
		probe_rc=0
		(cd "$root/_demo/esp-gc-root-probe" && env LLGO_ROOT="$root" "$llgo_bin" run -force-esp-clang -target="$emu_target" -emulator .) >"$probe_log" 2>&1 || probe_rc=$?
		if [[ "$probe_rc" != 0 ]] || ! grep -q "probe: OK" "$probe_log"; then
			echo "FAIL emu GC root probe (rc=$probe_rc)"
			tail -n 20 "$probe_log" | sed 's/^/  /'
			fail=1
		else
			echo "PASS emu GC root probe ($emu_target)"
		fi

		echo
		echo "== ESP32-S3 emulator Wi-Fi/lwIP/TLS/WS loop"
		if command -v esp-emu >/dev/null 2>&1 && command -v openssl >/dev/null 2>&1; then
			enum_llgo_bin
			s3_emu_dir="$tmp/s3-emu"
			mkdir -p "$s3_emu_dir"
			openssl req -x509 -newkey rsa:2048 -nodes \
				-keyout "$s3_emu_dir/key.pem" -out "$s3_emu_dir/cert.pem" \
				-days 1 -subj "/CN=192.168.4.1" \
				-addext "subjectAltName=IP:192.168.4.1" >/dev/null 2>&1
			python3 "$root/_demo/esp-net-s3/emu_servers.py" \
				--cert "$s3_emu_dir/cert.pem" --key "$s3_emu_dir/key.pem" \
				>"$s3_emu_dir/servers.log" 2>&1 &
			s3_servers_pid=$!
			for _ in 1 2 3 4 5 6 7 8 9 10; do
				if grep -q "servers ready" "$s3_emu_dir/servers.log" 2>/dev/null; then
					break
				fi
				sleep 0.2
			done
			if ! grep -q "servers ready" "$s3_emu_dir/servers.log" 2>/dev/null; then
				echo "FAIL S3 emu servers did not start"
				tail -n 10 "$s3_emu_dir/servers.log" | sed 's/^/  /'
				fail=1
			else
				for target in esp32s3 esp32s3-psram; do
					log="$s3_emu_dir/build-$target.log"
					if ! (cd "$root/_demo/esp-net-s3" && env LLGO_ROOT="$root" "$llgo_bin" build -tags emu_gate -force-esp-clang -target="$target" -obin -o "$s3_emu_dir/$target.bin" .) >"$log" 2>&1; then
						echo "FAIL build esp-net-s3 ($target)"
						tail -n 20 "$log" | sed 's/^/  /'
						fail=1
						continue
					fi
					emu_log="$s3_emu_dir/emu-$target.log"
					emu_rc=0
					timeout 45 esp-emu --chip esp32s3 --firmware "$s3_emu_dir/$target.bin" \
						--console usb-jtag --timeout 25s >"$emu_log" 2>&1 || emu_rc=$?
					if [[ "$emu_rc" != 0 ]] || ! grep -q "net: PASS" "$emu_log" ||
						! grep -q "net: TCP OK ping-tcp" "$emu_log" ||
						! grep -q "net: UDP OK ping-udp" "$emu_log" ||
						! grep -q "net: TLS OK" "$emu_log" ||
						! grep -q "net: WS OK ping-ws" "$emu_log"; then
						echo "FAIL S3 emu Wi-Fi loop ($target, rc=$emu_rc)"
						tail -n 20 "$emu_log" | sed 's/^/  /'
						fail=1
					else
						echo "PASS S3 emu Wi-Fi loop ($target): scan/assoc/DHCP/TCP/UDP/TLS/WS"
					fi
				done
			fi
			kill "$s3_servers_pid" 2>/dev/null || true
			wait "$s3_servers_pid" 2>/dev/null || true
		else
			echo "SKIP S3 emu Wi-Fi loop: esp-emu or openssl not found"
		fi

		echo
		echo "== ESP32-S31 emulator main-return regression"
		if [[ -z "$s31_idf_build" ]]; then
			echo "SKIP S31 emu: set ESP_S31_EMU_IDF_BUILD to an S31 factory boot fixture"
		elif [[ "$s31_build_failed" == 1 ]]; then
			echo "FAIL S31 emu: matrix app build failed"
		else
			s31_args=( "$s31_idf_build" )
			if [[ "$no_demos" == 0 ]]; then
				s31_args+=( "$s31_app" )
			fi
			if ! LLGO_BIN="$llgo_bin" "$root/dev/check_esp_s31_exit.sh" "${s31_args[@]}"; then
				fail=1
			fi
		fi
	fi
fi

echo
if [[ "$fail" != 0 ]]; then
	echo "check_esp_dev: FAILED"
	exit 1
fi
echo "check_esp_dev: OK"

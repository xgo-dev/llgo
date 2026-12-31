#!/usr/bin/env bash
# Regression check for pkg/esp (the baremetal ESP packages).
#
# Quick mode (`--quick`) runs `go vet ./pkg/esp/...`,
# `go test -cover ./pkg/esp/...` (parsing the coverage of every package that
# has tests and failing when any of them is below the gate, 90% by default),
# and the C glue coverage gate: host harnesses in pkg/esp/internal/cwrap are
# compiled with clang -fprofile-instr-generate -fcoverage-mapping, run, and
# measured with llvm-cov (every owned glue C file is either a harness target
# at >= 90% line coverage or documented as excluded in the manifest).
#
# The full mode adds the rest of the regression surface the host suite does
# not compile:
#   - `go test -tags esp32s31 ./pkg/esp/...` (the chip-tagged host tests and
#     register-sequence code; its coverage table is printed, the package list
#     is not gated because several peripheral packages carry chip-tagged
#     register helpers that only the baremetal backends call),
#   - `go test -tags esp32s3` over the S3-ported packages, coverage-gated at
#     the same threshold (their register helpers take an injectable register
#     window, so host tests drive them with a fake word map),
#   - `go test -tags esp32c3` over the C3-ported packages, coverage-gated at
#     the same threshold (the same injectable-register-window shape),
#   - a cross-check of the hand-transcribed register tables against the
#     ESP-IDF SOC headers (`go run ./pkg/esp/internal/regscheck`); it is
#     skipped with a note when no ESP-IDF tree is found (ESP_REQUIRE_REGSCHECK=1
#     turns the skip into a failure),
#   - a type-check of both baremetal profiles
#     (`go build -tags "llgo baremetal esp32s31"` and the esp32c3 profile),
#   - cross-target builds of a few demos through dev/test_esp_demos.sh; the
#     ESP32-S3/ESP32-C3 flash images also go through dev/dromcheck, which
#     verifies that the DROM window section is read-only and holds only
#     value tables (no pointer table can be moved out of the GC root range),
#   - an esp-emu smoke (the golden demos plus the early-panic and
#     stack-guard suites) when esp-emu is installed; a skipped test is
#     reported and fails the run, and ESP_REQUIRE_EMU=1 turns a missing
#     emulator into a failure.
#
# Usage:
#   pkg/esp/check.sh            # full check
#   pkg/esp/check.sh --quick    # host vet + coverage-gated unit tests
#   pkg/esp/check.sh --no-emu   # full check, skip the emulator smoke
#   pkg/esp/check.sh --no-demos # full check, skip the demo builds
#   pkg/esp/check.sh --help
#
# Environment:
#   LLGO_BIN=path           llgo compiler for the demo builds (also read from
#                           LLGO_TEST_COMPILER); when unset one is built from
#                           this tree into ${TMPDIR:-/tmp}/llgo-esp-check
#   ESP_EMU=path            esp-emu binary for the smoke (default: esp-emu in
#                           PATH; the smoke is skipped when it is missing)
#   ESP_CHECK_DEMOS="a b"   override the demo build list
#   ESP_COVER_MIN=90        coverage gate percentage
#   ESP_SKIP_C_COV=1        skip the cwrap C coverage tests (set internally
#                           for the package test sweeps; the dedicated step
#                           clears it)
#   ESP_REQUIRE_C_COV=1     fail instead of skip when the clang/llvm-cov
#                           toolchain is missing (the dedicated step sets it)
#   ESP_IDF_DIR=path        ESP-IDF tree for the register-table cross-check
#                           (also $IDF_PATH, ~/esp/idf-v611, ~/esp/esp-idf)
#   ESP_REQUIRE_REGSCHECK=1 fail instead of skip when no ESP-IDF tree is found
#
# esp-emu instances cannot run concurrently: do not run the emulator smoke
# in parallel with another emulator session.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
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

# The package test sweeps below run the cwrap tests too; skip the C coverage
# harnesses there so they run once, in the dedicated step.
export ESP_SKIP_C_COV=1

fail=0
tmp="$(mktemp -d "${TMPDIR:-/tmp}/esp-check.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT

# host_tests LABEL TAGS GATE [PKGS...]
# Runs `go test -cover` over ./pkg/esp/... (or PKGS when given, with TAGS
# when set), prints one line per package with its measured coverage, and
# fails (returns 1) when a test failed or, with GATE=1, when a package with
# tests is below cover_min.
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

echo "== go vet (host)"
if ! go vet ./pkg/esp/...; then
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
echo "== C glue coverage (clang/llvm-cov harnesses, >= 90% per file)"
if ! ESP_SKIP_C_COV=0 ESP_REQUIRE_C_COV=1 go test -count=1 -v ./pkg/esp/internal/cwrap/ -run '^(TestCScope|TestCCoverage)$'; then
	echo "C COVERAGE FAILED"
	fail=1
fi

if [[ "$quick" != 1 ]]; then
	echo
	echo "== esp32s31-tagged host tests (coverage listed, not gated)"
	if ! go vet -tags esp32s31 ./pkg/esp/...; then
		echo "VET (esp32s31 tags) FAILED"
		fail=1
	fi
	if ! host_tests esp32s31 esp32s31 0; then
		fail=1
	fi

	echo
	echo "== esp32s3-tagged host tests (S3-ported packages; coverage gated)"
	s3_pkgs="./pkg/esp/gpio ./pkg/esp/uart ./pkg/esp/i2c ./pkg/esp/spi ./pkg/esp/wdt ./pkg/esp/internal/mmio ./pkg/esp/internal/flash ./pkg/esp/ledc ./pkg/esp/rmt ./pkg/esp/pcnt ./pkg/esp/temp ./pkg/esp/touch ./pkg/esp/i2s ./pkg/esp/internal/gdma ./pkg/esp/nvs ./pkg/esp/adc ./pkg/esp/sleep ./pkg/esp/pm ./pkg/esp/core1 ./pkg/esp/lpcore ./pkg/esp/sntp ./pkg/esp/ws ./pkg/esp/wallclock ./pkg/esp/net ./pkg/esp/wifi ./pkg/esp/tls ./pkg/esp/lwip ./pkg/esp/ble ./pkg/esp/espnow ./pkg/esp/opus ./pkg/esp/wakenet ./pkg/esp/usbhost ./pkg/esp/sdcard ./pkg/esp/twai ./pkg/esp/dac ./pkg/esp/lcd ./pkg/esp/camera ./pkg/esp/chipinfo ./pkg/esp/internal/radio ./pkg/esp/internal/nimble ./pkg/esp/internal/mbedtls ./pkg/esp/internal/espsr ./pkg/esp/internal/opus"
	if ! go vet -tags esp32s3 $s3_pkgs; then
		echo "VET (esp32s3 tags) FAILED"
		fail=1
	fi
	# shellcheck disable=SC2086 # the package list is whitespace-separated
	if ! host_tests esp32s3 esp32s3 1 $s3_pkgs; then
		echo "TEST (esp32s3 tags) FAILED"
		fail=1
	fi

	echo
	echo "== esp32c3-tagged host tests (C3-ported packages; coverage gated)"
	if ! go vet -tags esp32c3 ./pkg/esp/...; then
		echo "VET (esp32c3 tags) FAILED"
		fail=1
	fi
	if ! host_tests esp32c3 esp32c3 1 ./pkg/esp/...; then
		echo "TEST (esp32c3 tags) FAILED"
		fail=1
	fi

	echo
	echo "== baremetal profile type-checks"
	for profile in "llgo baremetal esp32s31" "llgo baremetal esp32c3 esp32c3flash"; do
		if go build -tags "$profile" ./pkg/esp/...; then
			echo "PASS go build -tags \"$profile\" ./pkg/esp/..."
		else
			echo "FAIL go build -tags \"$profile\" ./pkg/esp/..."
			fail=1
		fi
	done
	if go build -tags "llgo baremetal esp32s3" $s3_pkgs; then
		echo "PASS go build -tags \"llgo baremetal esp32s3\" $s3_pkgs"
	else
		echo "FAIL go build -tags \"llgo baremetal esp32s3\" $s3_pkgs"
		fail=1
	fi

	if [[ "$no_demos" != 1 ]]; then
		echo
		echo "== demo cross-target build smoke"
		llgo_bin="${LLGO_BIN:-${LLGO_TEST_COMPILER:-}}"
		if [[ -z "$llgo_bin" ]]; then
			llgo_bin="${TMPDIR:-/tmp}/llgo-esp-check"
			echo "building llgo compiler -> $llgo_bin"
			if ! go build -tags=dev -o "$llgo_bin" ./cmd/llgo; then
				echo "FAIL could not build llgo compiler"
				exit 1
			fi
		fi
		if [[ ! -x "$llgo_bin" ]]; then
			echo "error: llgo binary is not executable: $llgo_bin" >&2
			exit 2
		fi
		demos="${ESP_CHECK_DEMOS:-esp-baremetal-periph esp-bt-s31 esp-bt-hfp-s31 esp-wifi-pool-s31 esp-wifi-c3 esp-stdlib-c3 esp-stdlib-c3-crypto esp-stdlib-c3-net esp-periph-c3 esp-periph-s31 esp-sleep-s31 esp-fs-s31 esp-ota-s31 esp-twai-s31 esp-hello-s3 esp-usbhost-s3 esp-coex-s3 esp-wifips-s3 esp-chipinfo-s3 esp-http-s3 esp-http-c3-wifiarena48k esp-apsta-c3 esp-fiberpool-c3 esp-sdcard-s3}"
		# shellcheck disable=SC2086 # the demo list is whitespace-separated
		if ! LLGO_TEST_COMPILER="$llgo_bin" bash "$root/dev/test_esp_demos.sh" $demos; then
			echo "FAIL demo build smoke"
			fail=1
		fi
	fi

	if [[ "$no_emu" != 1 ]]; then
		echo
		echo "== esp-emu smoke (golden + early-panic + stack-guard + ed25519 suites)"
		emu="${ESP_EMU:-$(command -v esp-emu || true)}"
		emu_tests='^(TestS31InitSmokeGolden|TestC3PeriphGolden|TestS3HelloGolden|TestS3PeriphGolden|TestEarlyPanicInitBanner|TestEarlyPanicGoroutineDump|TestEarlyPanicFaultReport|TestFiberStackGuardEmu|TestS31FiberStackSafe|TestEd25519LazyTableEmu|TestDESFlateLazyTableEmu|TestC3MainStackPanicEmu)$'
		if [[ -z "$emu" || ! -x "$emu" ]]; then
			echo "SKIP esp-emu smoke: esp-emu not found (set ESP_EMU); 12 emu tests not run"
			if [[ "${ESP_REQUIRE_EMU:-0}" == 1 ]]; then
				echo "FAIL esp-emu smoke: ESP_REQUIRE_EMU=1"
				fail=1
			fi
		else
			emu_log="$tmp/emu-smoke.log"
			emu_rc=0
			LLGO_EMBED_TESTS=1 LLGO_ROOT="$root" ESP_EMU="$emu" \
				go test -v ./cl/ -run "$emu_tests" -count=1 >"$emu_log" 2>&1 || emu_rc=$?
			cat "$emu_log"
			emu_skipped=$(grep -c '^--- SKIP:' "$emu_log" || true)
			if [[ "$emu_rc" != 0 ]]; then
				echo "FAIL esp-emu smoke"
				fail=1
			elif [[ "$emu_skipped" != 0 ]]; then
				echo "FAIL esp-emu smoke: $emu_skipped tests skipped (emu is present, nothing should skip)"
				fail=1
			else
				echo "PASS esp-emu smoke"
			fi
		fi
	fi
fi

echo
if [[ "$fail" != 0 ]]; then
	echo "check_esp: FAILED"
	exit 1
fi
echo "check_esp: OK"

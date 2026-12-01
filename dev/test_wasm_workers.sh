#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export LLGO_ROOT="${LLGO_ROOT:-${repo_root}}"
llgo_cmd="${LLGO:-llgo}"
node_cmd="${NODE:-node}"
wasm_tools_cmd="${WASM_TOOLS:-wasm-tools}"
wasm_opt_cmd="${WASMOPT:-wasm-opt}"
worker_fixture="${repo_root}/cmd/compiler/build/testdata/wasm-workers"
hardening_fixture="${repo_root}/cmd/compiler/build/testdata/wasm-hardening"
js_worker_fixture="${repo_root}/test/wasm/js-workers"
reflect_worker_fixture="${repo_root}/test/wasm/reflect-workers"
test_fixture="${repo_root}/cmd/compiler/build/testdata/wasm-test"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/llgo-wasm-workers.XXXXXX")"
browser_server=

cleanup() {
	if [[ -n "${browser_server}" ]]; then
		kill "${browser_server}" 2>/dev/null || true
		wait "${browser_server}" 2>/dev/null || true
	fi
	rm -rf "${work_dir}"
}
trap cleanup EXIT

run_with_timeout() {
	run_with_timeout_limit 300 "$@"
}

run_with_timeout_limit() {
	local seconds="$1"
	shift
	if command -v timeout >/dev/null 2>&1; then
		timeout "${seconds}s" "$@"
	else
		"$@"
	fi
}

require_tool() {
	if ! command -v "$1" >/dev/null 2>&1; then
		echo "$1 is required for the WebAssembly worker acceptance test" >&2
		exit 1
	fi
}

run_emscripten() {
	local workers="$1"
	local target="$2"
	local runner="$3"
	local fixture="$4"
	local expected="$5"
	local name="$6"
	shift 6
	local module="${work_dir}/${name}.mjs"
	local output="${work_dir}/${name}.out"

	LLGO_WASM_WORKERS="${workers}" "${llgo_cmd}" build -target "${target}" -o "${module}" "${fixture}"
	"${wasm_tools_cmd}" validate --features all "${work_dir}/${name}.wasm"
	run_with_timeout env "$@" "${node_cmd}" "${repo_root}/targets/${runner}" "${module}" "${name}" 2>&1 | tee "${output}"
	grep -Fxq "${expected}" "${output}"
}

run_reflect_worker_startups() {
	local workers="$1" target="$2" name="$3"
	local runner="${target}-runner.mjs"
	local attempt
	run_emscripten "${workers}" "${target}" "${runner}" \
		"${reflect_worker_fixture}" "wasm reflect workers ok" "${name}"
	# Remote worker initialization can request GC before the first Go fiber
	# starts. Repeat fresh processes to exercise that startup race, reusing
	# the compiled reflection fixture rather than recompiling it each time.
	for ((attempt = 2; attempt <= 20; attempt++)); do
		run_with_timeout "${node_cmd}" "${repo_root}/targets/${runner}" \
			"${work_dir}/${name}.mjs" "${name}" 2>&1 | tee "${work_dir}/${name}.out"
		grep -Fxq "wasm reflect workers ok" "${work_dir}/${name}.out"
	done
}

run_single_hardening() {
	local target="$1"
	local runner="$2"
	local name="$3"
	local module="${work_dir}/${name}.mjs"
	local output="${work_dir}/${name}.out"

	"${llgo_cmd}" build -target "${target}" -o "${module}" "${hardening_fixture}"
	"${wasm_tools_cmd}" validate --features all "${work_dir}/${name}.wasm"
	run_with_timeout env \
		LLGO_WASM_EXPECT_ARG="${name}" \
		LLGO_WASM_BLOCKED_G=1000 \
		"${node_cmd}" "${repo_root}/targets/${runner}" "${module}" "${name}" 2>&1 | tee "${output}"
	grep -Fxq "wasm hardening ok" "${output}"
}

run_worker_llgo_test() {
	local target="$1"
	local name="$2"
	local output="${work_dir}/${name}.out"

	# The worker test fixture runs multiple Wasm tests in one binary. Keep
	# its Go test alarm below the outer 300s process limit but allow CI variance.
	run_with_timeout env LLGO_WASM_WORKERS=2 "${llgo_cmd}" test \
		-target "${target}" -emulator -v -count=1 -timeout=180s \
		"${test_fixture}" 2>&1 | tee "${output}"
	grep -Fq "PASS" "${output}"
}

run_worker_go_test() {
	local target="$1"
	local output="${work_dir}/test-go-${target}.out"
	local module="${work_dir}/test-go-${target}.mjs"
	# Keep reflection with the language cases after a substantial live heap.
	# Reuse one complete module, but give forced-GC lifetime groups their own
	# process alarm so conservative heap growth cannot exhaust the shared one.
	local lifetime_tests='TestUintptrEscapes.*|TestRuntimeKeepAlive.*|TestGCViews|TestNestedPointerCaptureGCAndLoop|TestDeferCaptureStorageGC|TestUnsafeViewsEscapeAndGC'
	# AllocsPerRun reads process-wide counters. GOMAXPROCS(1) records the
	# requested setting but does not stop other browser workers from allocating.
	local alloc_test='^TestReflectTypeAssert$/^mismatch$'
	local language_skip="^(TestRuntimeNumGoroutineIncludesNewProc|TestGCConcurrentTypedMutation|TestEscapeTypedStack.*|${lifetime_tests})$|${alloc_test}"
	# Bound compilation separately from guest execution, as for the reused
	# groups below. All groups execute the same module and iteration counts.
	run_with_timeout_limit 600 env LLGO_WASM_WORKERS=2 "${llgo_cmd}" test \
		-c -target "${target}" -o "${module}" "${repo_root}/test/go"
	(
		cd "${repo_root}/test/go"
		run_with_timeout_limit 600 env LLGO_WASM_WORKERS=2 \
			"${node_cmd}" "${repo_root}/targets/${target}-runner.mjs" "${module}" \
			-test.v -test.count=1 -test.timeout=480s -test.skip "${language_skip}"
	) 2>&1 | tee "${output}"
	grep -Fxq "PASS" "${output}"
	run_with_timeout_limit 600 env LLGO_WASM_WORKERS=2 \
		"${node_cmd}" "${repo_root}/targets/${target}-runner.mjs" "${module}" \
		-test.v -test.count=1 -test.timeout=180s -test.run "${alloc_test}" \
		2>&1 | tee "${output}.reflect-alloc"
	grep -Fq -- '--- PASS: TestReflectTypeAssert/mismatch' "${output}.reflect-alloc"
	grep -Fxq "PASS" "${output}.reflect-alloc"
	run_with_timeout_limit 600 env LLGO_WASM_WORKERS=2 \
		"${node_cmd}" "${repo_root}/targets/${target}-runner.mjs" "${module}" \
		-test.v -test.count=1 -test.timeout=480s \
		-test.run '^TestGCConcurrentTypedMutation$' \
		2>&1 | tee "${output}.typed-mutation"
	grep -Fxq "PASS" "${output}.typed-mutation"
	run_with_timeout_limit 600 env LLGO_WASM_WORKERS=2 \
		"${node_cmd}" "${repo_root}/targets/${target}-runner.mjs" "${module}" \
		-test.v -test.count=1 -test.timeout=480s \
		-test.run '^TestEscapeTypedStack' \
		2>&1 | tee "${output}.stack-roots"
	grep -Fxq "PASS" "${output}.stack-roots"
	# These lifetime tests force many collections; keep their full workload
	# out of the shared language-suite alarm, reusing the same complete module.
	run_with_timeout_limit 600 env LLGO_WASM_WORKERS=2 \
		"${node_cmd}" "${repo_root}/targets/${target}-runner.mjs" "${module}" \
		-test.v -test.count=1 -test.timeout=480s \
		-test.run "^(${lifetime_tests})$" \
		2>&1 | tee "${output}.lifetime-roots"
	grep -Fxq "PASS" "${output}.lifetime-roots"
	# Native tests isolate this assertion with os/exec. Wasm cannot spawn
	# that subprocess itself; reuse the compiled module in a fresh process so
	# exiting goroutines cannot cancel the measured count increment.
	run_with_timeout env LLGO_WASM_WORKERS=2 \
		"${node_cmd}" "${repo_root}/targets/${target}-runner.mjs" "${module}" \
		-test.v -test.count=1 -test.timeout=180s \
		-test.run '^TestRuntimeNumGoroutineIncludesNewProc$' \
		2>&1 | tee "${output}.numgoroutine"
	grep -Fxq "PASS" "${output}.numgoroutine"
}

run_libffi_go_test() {
	local target="$1"
	local output="${work_dir}/test-go-libffi-${target:-gojs}.out"
	local target_args=()
	local env_args=(LLGO_WASM_WORKERS=1)
	if [[ -n "${target}" ]]; then
		target_args=(-target "${target}" -emulator)
	else
		env_args+=(GOOS=js GOARCH=wasm)
	fi
	run_with_timeout env "${env_args[@]}" "${llgo_cmd}" test "${target_args[@]}" \
		-tags=llgo.wasm.reflect.libffi -v -count=1 -timeout=180s \
		"${repo_root}/test/go" 2>&1 | tee "${output}"
	grep -Fxq "PASS" "${output}"
}

run_libffi_reflect() {
	local target="$1"
	local runner="$2"
	local name="$3"
	local module="${work_dir}/${name}.mjs"
	LLGO_WASM_WORKERS=1 "${llgo_cmd}" build -target "${target}" \
		-tags=llgo.wasm.reflect.libffi -o "${module}" "${repo_root}/benchmark/wasm/testdata/reflectcall"
	"${wasm_tools_cmd}" validate --features all "${module%.mjs}.wasm"
	run_with_timeout "${node_cmd}" "${repo_root}/targets/${runner}" "${module}" 2>&1 | tee "${module}.out"
	grep -Fxq "42 42" "${module}.out"
}

reject_libffi_workers() {
	local output="${work_dir}/libffi-workers-rejected.out"
	if LLGO_WASM_WORKERS=2 "${llgo_cmd}" build -target emscripten \
		-tags=llgo.wasm.reflect.libffi -o "${work_dir}/libffi-workers.mjs" \
		"${reflect_worker_fixture}" >"${output}" 2>&1; then
		echo "libffi reflection unexpectedly accepted multiple workers" >&2
		exit 1
	fi
	grep -Fq "llgo.wasm.reflect.libffi does not support WebAssembly workers" "${output}"
}

run_worker_pool_gc_test() {
	local output="${work_dir}/test-pool-gc-emscripten.out"
	run_with_timeout env LLGO_WASM_WORKERS=2 "${llgo_cmd}" test \
		-target emscripten -emulator -v -count=1 -timeout=180s \
		-run '^TestPool(AfterGC|ManyOwners)$' "${repo_root}/test/std/sync" 2>&1 | tee "${output}"
	grep -Fq "PASS" "${output}"
}

run_filesystem_acceptance() {
	local target runner workers mode module
	for target in emscripten emscripten-memory64; do
		runner="${target}-runner.mjs"
		for workers in 1 2; do
			mode=single
			if [[ "${workers}" = 2 ]]; then mode=workers; fi
			module="${work_dir}/fs-${mode}-${target}.mjs"
			LLGO_WASM_WORKERS="${workers}" "${llgo_cmd}" build -target "${target}" \
				-o "${module}" "${repo_root}/cmd/compiler/build/testdata/wasm-browser-fs"
			"${wasm_tools_cmd}" validate --features all "${module%.mjs}.wasm"
			local stress_args=()
			if [[ "${workers}" = 2 ]]; then stress_args=(--gc-stress); fi
			run_with_timeout "${node_cmd}" "${repo_root}/targets/${runner}" "${module}" "fs-${mode}" "${stress_args[@]}" \
				2>&1 | tee "${module}.out"
			grep -Fxq "wasm filesystem ok" "${module}.out"
		done
	done
}

find_browser() {
	if [[ -n "${CHROME:-}" && -x "${CHROME}" ]]; then
		printf '%s\n' "${CHROME}"
		return
	fi
	local candidate
	for candidate in google-chrome google-chrome-stable chromium chromium-browser; do
		if command -v "${candidate}" >/dev/null 2>&1; then
			command -v "${candidate}"
			return
		fi
	done
	for candidate in \
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
		"/Applications/Chromium.app/Contents/MacOS/Chromium"; do
		if [[ -x "${candidate}" ]]; then
			printf '%s\n' "${candidate}"
			return
		fi
	done
	echo "Chrome or Chromium is required for WebAssembly worker browser acceptance" >&2
	return 1
}

run_browser_acceptance() {
	local browser="$1"
	cp "${worker_fixture}/browser.html" "${work_dir}/browser.html"
	"${node_cmd}" "${worker_fixture}/server.mjs" "${work_dir}" 8123 &
	browser_server=$!
	for _ in {1..50}; do
		if curl -fsS http://127.0.0.1:8123/ >/dev/null 2>&1; then
			break
		fi
		sleep 0.1
	done
	curl -fsS http://127.0.0.1:8123/ >/dev/null

	local module
	for module in workers-emscripten.mjs workers-memory64.mjs hardening-workers-emscripten.mjs hardening-workers-memory64.mjs \
		js-workers-2-emscripten.mjs js-workers-2-memory64.mjs js-workers-4-emscripten.mjs js-workers-4-memory64.mjs \
		reflect-workers-2-emscripten.mjs reflect-workers-2-memory64.mjs reflect-workers-4-emscripten.mjs reflect-workers-4-memory64.mjs \
		fs-single-emscripten.mjs fs-workers-emscripten.mjs fs-single-emscripten-memory64.mjs fs-workers-emscripten-memory64.mjs \
		libffi-reflect-emscripten.mjs libffi-reflect-memory64.mjs; do
		echo "browser worker acceptance: ${module}"
		run_with_timeout "${node_cmd}" "${worker_fixture}/browser-runner.mjs" \
			"${browser}" "http://127.0.0.1:8123/browser.html?module=${module}"
	done

	kill "${browser_server}"
	wait "${browser_server}" 2>/dev/null || true
	browser_server=
}

require_tool "${llgo_cmd}"
require_tool "${node_cmd}"
require_tool "${wasm_tools_cmd}"
require_tool "${wasm_opt_cmd}"
require_tool curl
export WASMOPT="${wasm_opt_cmd}"

"${node_cmd}" --test "${repo_root}/test/wasm/workers/browser-process.test.mjs"
reject_libffi_workers

# Preserve the single-worker R2 behavior while adding the worker backend.
run_single_hardening emscripten emscripten-runner.mjs hardening-single-emscripten
run_single_hardening emscripten-memory64 emscripten-memory64-runner.mjs hardening-single-memory64

# EC32 and EC64 run the same scheduler, GC, C-boundary, and lifecycle probes.
run_emscripten 2 emscripten emscripten-runner.mjs \
	"${worker_fixture}" "wasm workers ok" workers-emscripten
run_emscripten 2 emscripten-memory64 emscripten-memory64-runner.mjs \
	"${worker_fixture}" "wasm workers ok" workers-memory64
for workers in 2 4; do
	run_emscripten "${workers}" emscripten emscripten-runner.mjs \
		"${js_worker_fixture}" "wasm js workers ok" "js-workers-${workers}-emscripten"
	run_emscripten "${workers}" emscripten-memory64 emscripten-memory64-runner.mjs \
		"${js_worker_fixture}" "wasm js workers ok" "js-workers-${workers}-memory64"
	run_reflect_worker_startups "${workers}" emscripten "reflect-workers-${workers}-emscripten"
	run_reflect_worker_startups "${workers}" emscripten-memory64 "reflect-workers-${workers}-memory64"
done
run_emscripten 2 emscripten emscripten-runner.mjs \
	"${hardening_fixture}" "wasm hardening ok" hardening-workers-emscripten \
	LLGO_WASM_EXPECT_ARG=hardening-workers-emscripten LLGO_WASM_BLOCKED_G=1000
run_emscripten 2 emscripten-memory64 emscripten-memory64-runner.mjs \
	"${hardening_fixture}" "wasm hardening ok" hardening-workers-memory64 \
	LLGO_WASM_EXPECT_ARG=hardening-workers-memory64 LLGO_WASM_BLOCKED_G=1000

# Verify that the public test command selects and executes the worker runtime.
run_worker_llgo_test emscripten test-workers-emscripten
run_worker_llgo_test emscripten-memory64 test-workers-memory64
run_worker_pool_gc_test
run_worker_go_test emscripten
run_worker_go_test emscripten-memory64
run_libffi_go_test emscripten
run_libffi_go_test emscripten-memory64
run_libffi_go_test ""
run_libffi_reflect emscripten emscripten-runner.mjs libffi-reflect-emscripten
run_libffi_reflect emscripten-memory64 emscripten-memory64-runner.mjs libffi-reflect-memory64
run_filesystem_acceptance

run_browser_acceptance "$(find_browser)"

echo "multi-worker WebAssembly runtime checks passed"

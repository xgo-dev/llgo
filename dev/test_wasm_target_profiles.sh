#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
llgo_cmd="${LLGO:-llgo}"
node_cmd="${NODE:-node}"
wasmer_cmd="${WASMER:-wasmer}"
fixture="${repo_root}/cmd/compiler/build/testdata/wasm-profile"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/llgo-wasm-target-profiles.XXXXXX")"
trap 'rm -rf "${work_dir}"' EXIT

assert_wasm_module() {
	local module="$1"
	local magic
	magic="$(od -An -t x1 -N 4 "${module}" | tr -d '[:space:]')"
	if [[ "${magic}" != "0061736d" ]]; then
		echo "${module}: expected WebAssembly magic, got ${magic:-<empty>}" >&2
		exit 1
	fi
}

run_node() {
	local runner="$1"
	shift
	if command -v timeout >/dev/null 2>&1; then
		timeout 60s "${node_cmd}" "${repo_root}/targets/${runner}" "$@"
	else
		"${node_cmd}" "${repo_root}/targets/${runner}" "$@"
	fi
}

build_emscripten() {
	local target="$1"
	local name="$2"
	local module="${work_dir}/${name}.mjs"
	local runner="emscripten-runner.mjs"
	if [[ "${target}" == "emscripten-memory64" ]]; then
		runner="emscripten-memory64-runner.mjs"
	fi

	"${llgo_cmd}" build -target "${target}" -o "${module}" "${fixture}"
	assert_wasm_module "${work_dir}/${name}.wasm"
	run_node "${runner}" "${module}"
}

build_wasi() {
	local target="$1"
	local name="$2"
	local module="${work_dir}/${name}.wasm"

	"${llgo_cmd}" build -target "${target}" -o "${module}" "${fixture}"
	assert_wasm_module "${module}"
	if command -v timeout >/dev/null 2>&1; then
		RUST_LOG=off timeout 60s "${wasmer_cmd}" run --enable-exceptions --enable-simd --stack-size=1048576 "${module}"
	else
		RUST_LOG=off "${wasmer_cmd}" run --enable-exceptions --enable-simd --stack-size=1048576 "${module}"
	fi
}

build_emscripten emscripten emscripten
build_emscripten emscripten-memory64 emscripten-memory64

# Independent programs must not inherit another initial's runtime/local-context
# requirements, including when consuming warm package archives (#2610). This is
# part of the existing profile smoke job rather than a new CI matrix.
size_fixture="${repo_root}/benchmark/binary_size"
for variant in single grouped warm-single; do
	args=("${size_fixture}/cprintf")
	if [[ "${variant}" == grouped ]]; then
		args+=("${size_fixture}/println" "${size_fixture}/fmtprintf")
	fi
	"${llgo_cmd}" build -target emscripten -o "${work_dir}/${variant}/" "${args[@]}"
done
for variant in grouped warm-single; do
	cmp "${work_dir}/single/cprintf.wasm" "${work_dir}/${variant}/cprintf.wasm"
	cmp "${work_dir}/single/cprintf.mjs" "${work_dir}/${variant}/cprintf.mjs"
done
run_node emscripten-runner.mjs "${work_dir}/grouped/cprintf.mjs"

raw_js="${work_dir}/raw-js.mjs"
GOOS=js GOARCH=wasm "${llgo_cmd}" build -o "${raw_js}" "${fixture}"
assert_wasm_module "${work_dir}/raw-js.wasm"
run_node emscripten-runner.mjs --browser-only "${raw_js}"

build_wasi wasi wasi

# Compile the same Go layout/overflow checks with gc as an independent oracle.
for goos in js wasip1; do
	GOOS="${goos}" GOARCH=wasm go build -o "${work_dir}/gc-${goos}.wasm" "${fixture}"
done
GOMAXPROCS=1 "${repo_root}/dev/run_go_js_wasm.sh" \
    "${node_cmd}" "$(go env GOROOT)/lib/wasm/wasm_exec_node.js" "${work_dir}/gc-js.wasm"
GOMAXPROCS=1 "${wasmer_cmd}" run "${work_dir}/gc-wasip1.wasm"

raw_wasi="${work_dir}/raw-wasip1.wasm"
GOOS=wasip1 GOARCH=wasm "${llgo_cmd}" build -o "${raw_wasi}" "${fixture}"
assert_wasm_module "${raw_wasi}"
if command -v timeout >/dev/null 2>&1; then
	RUST_LOG=off timeout 60s "${wasmer_cmd}" run --enable-exceptions --enable-simd --stack-size=1048576 "${raw_wasi}"
else
	RUST_LOG=off "${wasmer_cmd}" run --enable-exceptions --enable-simd --stack-size=1048576 "${raw_wasi}"
fi

# LLGoFiles and go:linkname bypass the native-only Go cgo frontend. Execute
# narrow C arguments, ellipsis calls, native function values and Go word/slice
# exports on every profile.
variadic_package="${repo_root}/test/llgoext"
export_abi_package="${repo_root}/test/llgoext/wasmexportabi"
for target in emscripten emscripten-memory64 wasi; do
	"${llgo_cmd}" test -target "${target}" -emulator -v -count=1 -timeout=90s \
		-run '^(TestLinkname.*CVariadicCall|TestLinknameNarrowC)' "${variadic_package}"
	"${llgo_cmd}" test -target "${target}" -emulator -O0 -v -count=1 -timeout=90s "${export_abi_package}"
done
GOOS=js GOARCH=wasm "${llgo_cmd}" test -emulator -v -count=1 -timeout=90s \
	-run '^(TestLinkname.*CVariadicCall|TestLinknameNarrowC)' "${variadic_package}"
GOOS=js GOARCH=wasm "${llgo_cmd}" test -emulator -O0 -v -count=1 -timeout=90s "${export_abi_package}"

echo "WebAssembly target profile checks passed"

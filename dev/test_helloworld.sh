#!/usr/bin/env bash

set -euo pipefail

if [[ $# -ne 1 || ! "$1" =~ ^1\.[0-9]+$ ]]; then
	echo "usage: $0 <go.mod version>" >&2
	exit 2
fi
mod_version=$1

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export LLGO_ROOT="${LLGO_ROOT:-${repo_root}}"

llgo_cmd="${LLGO:-llgo}"
if [[ "${llgo_cmd}" != */* ]]; then
	llgo_cmd="$(command -v "${llgo_cmd}")"
elif [[ "${llgo_cmd}" != /* ]]; then
	llgo_cmd="$(cd "$(dirname "${llgo_cmd}")" && pwd)/$(basename "${llgo_cmd}")"
fi

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/llgo-hello.XXXXXX")"
trap 'rm -rf "${work_dir}"' EXIT
export GOTOOLCHAIN=local
export GOWORK=off

hello_dir="${work_dir}/helloworld"
mkdir -p "${hello_dir}"
cat >"${hello_dir}/go.mod" <<EOF
module hello

go ${mod_version}
EOF
cat >"${hello_dir}/main.go" <<'EOF'
package main

/*
#include <stdio.h>
static void c_hello(void) {
	printf("Hello, LLGo!\n");
	fflush(stdout);
}
*/
import "C"

import "fmt"

func main() {
	fmt.Println("Hello, LLGo!")
	println("Hello, LLGo!")
	C.c_hello()
}
EOF
(
	cd "${hello_dir}"
	if [[ "${OS:-}" == "Windows_NT" || "${RUNNER_OS:-}" == "Windows" ]]; then
		output="$(LLGO_STDIO_NOBUF=1 "${llgo_cmd}" run . 2>&1)" && status=0 || status=$?
	else
		output="$("${llgo_cmd}" run . 2>&1)" && status=0 || status=$?
	fi
	if [[ "${status}" -ne 0 ]]; then
		printf '%s\n' "${output}" >&2
		exit "${status}"
	fi
	printf '%s\n' "${output}"
	hello_count="$(grep -Fxc "Hello, LLGo!" <<<"${output}" || true)"
	if [[ "${hello_count}" -ne 3 ]]; then
		echo "expected three Hello, LLGo! lines, got ${hello_count}" >&2
		exit 1
	fi
)

if [[ "${LLGO_HELLO_EMBED:-1}" != 0 && "${LLGO_HELLO_EMBED:-1}" != false ]]; then
	embed_target="${LLGO_HELLO_EMBED_TARGET:-cortex-m3}"
	embed_dir="${work_dir}/embed"
	mkdir -p "${embed_dir}"
	cat >"${embed_dir}/go.mod" <<EOF
module embed-smoke

go ${mod_version}
EOF
	cat >"${embed_dir}/main.go" <<'EOF'
package main

func main() {}
EOF
	(
		cd "${embed_dir}"
		"${llgo_cmd}" build -v -target "${embed_target}" -o demo.out .
		test -s demo.out
	)
fi

echo "Hello World smoke test passed with $(go env GOVERSION), go.mod ${mod_version}"

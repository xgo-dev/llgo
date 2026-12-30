#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ $# -ne 1 ]]; then
	echo "usage: $0 <1.24|...|1.27|exact-version>" >&2
	exit 2
fi
requested=$1

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/llgo-rt-ver.XXXXXX")"
trap 'rm -rf "${work_dir}"' EXIT

llgo_cmd="${LLGO:-}"
if [[ -z "${llgo_cmd}" ]]; then
	llgo_cmd="${work_dir}/llgo"
	(cd "${repo_root}" && go build -o "${llgo_cmd}" ./cmd/llgo)
elif [[ "${llgo_cmd}" != */* ]]; then
	llgo_cmd="$(command -v "${llgo_cmd}")"
elif [[ "${llgo_cmd}" != /* ]]; then
	llgo_cmd="$(cd "$(dirname "${llgo_cmd}")" && pwd)/$(basename "${llgo_cmd}")"
fi

proj_dir="${work_dir}/proj"
mkdir -p "${proj_dir}"
cat >"${proj_dir}/go.mod" <<'EOF'
module example.com/llgo-runtime-version-smoke

go 1.24
EOF
cat >"${proj_dir}/main_test.go" <<'EOF'
package main

import (
	"runtime"
	"sync"
	"testing"
)

func TestRuntimeOverlaySmoke(t *testing.T) {
	ch := make(chan int, 2)
	var wg sync.WaitGroup
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			ch <- v * 10
		}(i)
	}
	wg.Wait()
	if got := <-ch + <-ch; got != 30 {
		t.Fatalf("channel sum = %d, want 30", got)
	}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		panic("sentinel")
	}()
	if recovered != "sentinel" {
		t.Fatalf("recovered = %v, want sentinel", recovered)
	}
	runtime.GC()
}
EOF

LLGO_ROOT="${repo_root}" GOWORK=off \
	"${repo_root}/dev/with_go_version.sh" "${requested}" \
	"${llgo_cmd}" test -C "${proj_dir}" -cache-dir "${work_dir}/cache" -count=1 -v .

case "${requested}" in
	1.27|1.27.*)
		(
			cd "${repo_root}"
			"${repo_root}/dev/with_go_version.sh" "${requested}" \
				go test -count=1 ./internal/runtime/gc
		)
		;;
esac

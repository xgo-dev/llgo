#!/usr/bin/env bash
set -euxo pipefail

# Run outside any checkout without LLGO_ROOT so executable-relative discovery is tested.
unset LLGO_ROOT LLVM_CONFIG
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"

root=$(llgo env LLGO_ROOT)
test "$root" = /usr/lib/llgo
test "$(readlink /usr/bin/llgo)" = /usr/lib/llgo/bin/llgo
test -x /usr/lib/llgo/bin/llgo
test -f "$root/targets/wasi.json"
goroot=$(llgo env GOROOT)
test -n "$goroot"
test -d "$goroot/src/runtime"
command -v pkg-config >/dev/null
llgo version

# Verify the released pure-Go binary has no dynamic libLLVM dependency.
ldd_out="$(ldd "$root/bin/llgo" 2>&1 || true)"
printf '%s\n' "$ldd_out"
if grep -qiE 'libLLVM|not found' <<<"$ldd_out"; then
    echo "unexpected dynamic library dependency in pure-Go llgo binary" >&2
    exit 1
fi

# Compile and run a multi-goroutine + C interop program from /tmp without LLGO_ROOT.
cat > go.mod <<'MODULE'
module example.com/llgo-release-smoke

go 1.24
MODULE
cat > main.go <<'GO'
package main

//llgo:link cAbs C.abs
func cAbs(value int32) int32 { return 0 }

func main() {
	done := make(chan int32, 1)
	go func() {
		done <- cAbs(-42)
	}()
	println("llgo-release-ok:", <-done)
}
GO

GOWORK=off llgo build -O2 -cache-dir="$work/cache" -o "$work/hello" .
out="$("$work/hello" 2>&1)"
test "$out" = "llgo-release-ok: 42"

# Verify -target=wasi resolves /usr/lib/llgo/targets/wasi.json automatically without LLGO_ROOT.
GOWORK=off llgo ir -target=wasi -cache-dir="$work/cache" . > "$work/wasi.ll"
grep -q 'wasm32-unknown-wasip1' "$work/wasi.ll"

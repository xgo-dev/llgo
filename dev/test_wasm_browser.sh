#!/usr/bin/env bash
set -euo pipefail

llgo_bin=${LLGO:?set LLGO to the llgo executable}
repo_root=${LLGO_ROOT:-$(git rev-parse --show-toplevel)}
browser_bin=${BROWSER_BIN:-}
if [[ -z "$browser_bin" ]]; then
	for candidate in google-chrome-stable google-chrome chromium chromium-browser; do
		if command -v "$candidate" >/dev/null 2>&1; then
			browser_bin=$(command -v "$candidate")
			break
		fi
	done
fi
if [[ -z "$browser_bin" && -x "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" ]]; then
	browser_bin="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
fi
if [[ -z "$browser_bin" ]]; then
	echo "a Chrome or Chromium executable is required" >&2
	exit 1
fi

work_dir=$(mktemp -d "${TMPDIR:-/tmp}/llgo-wasm-browser.XXXXXX")
trap 'rm -rf "$work_dir"' EXIT

cat >"$work_dir/main.go" <<'EOF'
package main

import (
	"bytes"
	"crypto/rand"
	"syscall/js"
)

func main() {
	// Read more than 64 KiB and check that both ends were filled.
	buf := make([]byte, 65536+32)
	if n, err := rand.Read(buf); err != nil || n != len(buf) ||
		bytes.Equal(buf[:32], make([]byte, 32)) ||
		bytes.Equal(buf[65536:], make([]byte, 32)) {
		panic("crypto/rand did not fill the buffer")
	}
	done := make(chan struct{})
	callback := js.FuncOf(func(js.Value, []js.Value) any {
		close(done)
		return nil
	})
	js.Global().Call("setTimeout", callback, 0)
	<-done
	callback.Release()
	js.Global().Get("document").Call("getElementById", "result").Set("textContent", "PASS")
	println("real-browser random and callback: PASS")
}
EOF

export GOENV=off LLGO_ROOT="$repo_root"
mkdir "$work_dir/gojs" "$work_dir/emscripten" "$work_dir/growable"
GOOS=js GOARCH=wasm "$llgo_bin" build -o "$work_dir/gojs/browser.wasm" "$work_dir/main.go"
"$llgo_bin" build -target emscripten -o "$work_dir/emscripten/browser.mjs" "$work_dir/main.go"
test -s "$work_dir/gojs/wasm_exec.js"
test -s "$work_dir/emscripten/browser.wasm"

# Keep the default browser-host and filesystem-snapshot paths covered by the smoke test.
for artifact in gojs/browser.wasm emscripten/browser.mjs; do
	echo "Testing $artifact in Chrome"
	CHROME="$browser_bin" "${NODE:-node}" "$repo_root/dev/test_wasm_browser.mjs" \
		"$work_dir/$artifact" "real-browser random and callback: PASS"
done

# Exercise the resizable-memory path explicitly. EMCC_CFLAGS is scoped to this
# build so the default ESM host remains covered above.
mkdir -p "$work_dir/growable"
EMCC_CFLAGS="${EMCC_CFLAGS:+$EMCC_CFLAGS }-sGROWABLE_ARRAYBUFFERS=2" \
	"$llgo_bin" build -target emscripten -o "$work_dir/growable/browser.mjs" "$work_dir/main.go"
test -s "$work_dir/growable/browser.wasm"
export LLGO_BROWSER_REQUIRE_RESIZABLE_MEMORY=1
CHROME="$browser_bin" "${NODE:-node}" "$repo_root/dev/test_wasm_browser.mjs" \
	"$work_dir/growable/browser.mjs" "real-browser random and callback: PASS"

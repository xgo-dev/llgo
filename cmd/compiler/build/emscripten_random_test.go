package build

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
)

func TestEmscriptenRandomFill(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	shim := filepath.Join(env.LLGoRuntimeDir(), "internal", "clite", "emscripten", "_wrap", "random_js.js")
	cmd := exec.Command(node, "-e", `
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { runInNewContext, runInThisContext } = require('node:vm');
let library;
globalThis.addToLibrary = entries => { library = entries; };
runInThisContext(readFileSync(process.argv[1], 'utf8'));
globalThis.llgoRandomFill = library.$llgoRandomFill;
const size = 65537;
const resizable = new ArrayBuffer(size + 2, { maxByteLength: size + 4 });
const cases = [[new ArrayBuffer(size + 2), false], [new SharedArrayBuffer(size + 2), true]];
if (resizable.resizable) cases.push([resizable, true]);
const growable = runInNewContext('new SharedArrayBuffer(size + 2, { maxByteLength: size + 4 })', { size });
if (growable.growable) {
  // A shared buffer from another realm does not match this realm's constructor.
  assert.equal(growable instanceof SharedArrayBuffer, false);
  cases.push([growable, true]);
}
for (const [buffer, copies] of cases) {
  globalThis.HEAPU8 = new Uint8Array(buffer);
  const calls = [];
  globalThis.randomFill = bytes => {
    assert.equal(bytes.buffer instanceof SharedArrayBuffer, false);
    assert.ok(!bytes.buffer.resizable);
    assert.equal(bytes.buffer === buffer, !copies);
    calls.push(bytes.length);
    bytes.fill(42);
    // Emscripten releases return either 0 or undefined on success.
  };
  assert.equal(library.random_get(1, size), 0);
  assert.deepEqual(calls, [65536, 1]);
  assert.equal(HEAPU8[0], 0);
  assert.equal(HEAPU8[size + 1], 0);
  assert.ok(HEAPU8.subarray(1, size + 1).every(value => value === 42));
  assert.equal(library.random_get(1, 0), 0);
  assert.deepEqual(calls, [65536, 1]);
}
globalThis.randomFill = () => 58;
assert.equal(library.random_get(1, size), 58);
`, shim)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Emscripten random bridge: %v\n%s", err, out)
	}
}

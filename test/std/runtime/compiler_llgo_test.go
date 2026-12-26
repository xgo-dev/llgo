//go:build llgo

package runtime_test

import (
	"runtime"
	"testing"
)

// This suite runs as native executables and under the Wasm providers. Exercise
// constant folding and a type-level use, rather than only a runtime value.
func TestCompilerIdentity(t *testing.T) {
	const name = runtime.Compiler
	const description = name + " toolchain"
	var bytes [len(name)]byte
	switch name {
	case "llgo":
		if description != "llgo toolchain" || len(bytes) != 4 {
			t.Fatalf("Compiler = %q, description = %q, type length = %d", name, description, len(bytes))
		}
	case "gc":
		if description != "gc toolchain" || len(bytes) != 2 {
			t.Fatalf("Compiler = %q, description = %q, type length = %d", name, description, len(bytes))
		}
	default:
		t.Fatalf("Compiler = %q, want \"llgo\" or \"gc\"", name)
	}
}

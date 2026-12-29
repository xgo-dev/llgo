//go:build cgo && !wasm

package c11

import "testing"

func TestCgoObjectLikeMacrosAndConversions(t *testing.T) {
	if msg := runCgoBasicObjectMacro(); msg != "" {
		t.Fatalf("runCgoBasicObjectMacro failed: %s", msg)
	}
}

func TestCgoDeferAndCallbackFunctionPointers(t *testing.T) {
	if msg := runCgoDeferCallbacks(); msg != "" {
		t.Fatalf("runCgoDeferCallbacks failed: %s", msg)
	}
}

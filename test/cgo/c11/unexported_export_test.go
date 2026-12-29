//go:build cgo && !wasm

package c11

import (
	"runtime"
	"testing"
)

func TestUnexportedExportCallbackAndFuncPtr(t *testing.T) {
	before := runtime.NumCgoCall()
	if got := callUnexportedDirect(15, 7); got != 37 {
		t.Fatalf("callUnexportedDirect(15, 7) = %d, want 37", got)
	}
	if got := callUnexportedViaFuncPtr(20, 5); got != 45 {
		t.Fatalf("callUnexportedViaFuncPtr(20, 5) = %d, want 45", got)
	}
	if got := callUnexportedViaTypedefCast(9, 11); got != 29 {
		t.Fatalf("callUnexportedViaTypedefCast(9, 11) = %d, want 29", got)
	}
	after := runtime.NumCgoCall()
	if after < before+3 {
		t.Fatalf("runtime.NumCgoCall() = %d after 3 C calls (before=%d), want >= %d", after, before, before+3)
	}
}

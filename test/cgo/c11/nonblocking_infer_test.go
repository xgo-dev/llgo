//go:build cgo && !wasm

package c11

import (
	"math"
	"syscall"
	"testing"
)

func TestInlineNonBlockingInferenceE2E(t *testing.T) {
	if got := nbInferAdd(17, 25); got != 42 {
		t.Fatalf("nbInferAdd(17, 25) = %d, want 42", got)
	}
	if got := nbInferPointSum(19, 23); got != 42 {
		t.Fatalf("nbInferPointSum(19, 23) = %d, want 42", got)
	}
	if n, s := nbInferStrlenCopy("llgo-leaf"); n != 9 || s != "llgo-leaf" {
		t.Fatalf("nbInferStrlenCopy = (%d, %q), want (9, \"llgo-leaf\")", n, s)
	}
	if got := nbInferSinAbs(-math.Pi / 2); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("nbInferSinAbs(-pi/2) = %v, want 1.0", got)
	}

	// Two-return errno capture on an inferred nonblocking inline C helper.
	if v, err := nbInferErrnoCheck(21); err != nil || v != 42 {
		t.Fatalf("nbInferErrnoCheck(21) = (%d, %v), want (42, nil)", v, err)
	}
	v, err := nbInferErrnoCheck(-5)
	if v != -1 {
		t.Fatalf("nbInferErrnoCheck(-5) value = %d, want -1", v)
	}
	if errno, ok := err.(syscall.Errno); !ok || errno != syscall.EINVAL {
		t.Fatalf("nbInferErrnoCheck(-5) err = %T(%v), want EINVAL", err, err)
	}

	// Blocking inline C controls (loop, recursion, Go //export callback).
	if got := nbInferLoopSum(10); got != 55 {
		t.Fatalf("nbInferLoopSum(10) = %d, want 55", got)
	}
	if got := nbInferRecFact(6); got != 720 {
		t.Fatalf("nbInferRecFact(6) = %d, want 720", got)
	}
	if got := nbInferCallGo(13); got != 40 {
		t.Fatalf("nbInferCallGo(13) = %d, want 40", got)
	}
}

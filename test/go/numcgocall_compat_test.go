package gotest

import (
	"bytes"
	"runtime"
	"runtime/pprof"
	"testing"
)

func TestRuntimeNumCgoCallAndMemProfileCompat(t *testing.T) {
	n0 := runtime.NumCgoCall()
	if n0 < 0 {
		t.Fatalf("runtime.NumCgoCall() = %d, want >= 0", n0)
	}
	n1 := runtime.NumCgoCall()
	if n1 < n0 {
		t.Fatalf("runtime.NumCgoCall() regressed: %d < %d", n1, n0)
	}

	var recs [8]runtime.MemProfileRecord
	n, _ := runtime.MemProfile(recs[:], true)
	if n < 0 {
		t.Fatalf("runtime.MemProfile returned negative count %d", n)
	}
	var buf bytes.Buffer
	if err := pprof.WriteHeapProfile(&buf); err != nil {
		t.Fatalf("pprof.WriteHeapProfile: %v", err)
	}
}

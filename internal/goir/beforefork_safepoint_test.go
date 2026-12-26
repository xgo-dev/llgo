package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

// TestBeforeForkAndSTWRuntimeSymsMarkLocalSafepoint verifies that runtime STW
// parking and fork-synchronization entrypoints always report LocalSafepoint=true
// in package summaries (even as bodyless declarations in package syscall) so
// callers root live heap pointers across BeforeFork and exitsyscall.
func TestBeforeForkAndSTWRuntimeSymsMarkLocalSafepoint(t *testing.T) {
	p := goir.NewPackage("syscall", 8, 8)
	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)

	syms := []string{
		"syscall.runtime_BeforeFork",
		"runtime.gcBeforeFork",
		"runtime.gcSTWPark",
		"runtime.entersyscall",
		"runtime.entersyscallblock",
		"runtime.exitsyscall",
	}
	for _, sym := range syms {
		p.NewFunc(sym, voidSig)
	}
	p.Freeze()
	sum := goir.ComputeSummary(p)
	for _, sym := range syms {
		fs, ok := sum.Func(sym)
		if !ok {
			t.Fatalf("missing summary for %s", sym)
		}
		if !fs.LocalSafepoint {
			t.Errorf("%s must have LocalSafepoint=true in ComputeSummary", sym)
		}
	}
}

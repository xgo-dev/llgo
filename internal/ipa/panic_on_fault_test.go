package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestHasPanicOnFaultIgnoresRuntimeLinknameDef verifies that package runtime's
// own //go:linkname definition of runtime/debug.setPanicOnFault (seeded because
// runtime retains all functions) does not falsely set HasPanicOnFault() == true
// when no non-runtime package references SetPanicOnFault or setPanicOnFault.
func TestHasPanicOnFaultIgnoresRuntimeLinknameDef(t *testing.T) {
	rtSum := &goir.RawSummary{
		PkgPath: "runtime",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.init", IsRoot: true},
			{Sym: "runtime/debug.setPanicOnFault", IsRoot: true},
		},
	}
	plainMain := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"runtime"}},
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true},
		},
	}
	factsPlain := ipa.Analyze([]*goir.RawSummary{rtSum, plainMain}, ipa.PlanOptions{EntryID: "main"})
	if factsPlain.HasPanicOnFault() {
		t.Fatal("runtime-only definition of runtime/debug.setPanicOnFault must not set HasPanicOnFault() == true")
	}

	callerMain := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"runtime"}},
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true, DirectCalls: []string{"runtime/debug.setPanicOnFault"}},
		},
	}
	factsCalled := ipa.Analyze([]*goir.RawSummary{rtSum, callerMain}, ipa.PlanOptions{EntryID: "main"})
	if !factsCalled.HasPanicOnFault() {
		t.Fatal("non-runtime call to runtime/debug.setPanicOnFault must set HasPanicOnFault() == true")
	}
	if factsPlain.SliceHash("main") == factsCalled.SliceHash("main") {
		t.Fatal("SliceHash(main) must differ when HasPanicOnFault flips")
	}
}

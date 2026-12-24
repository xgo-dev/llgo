package ipa

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

// TestLinknameDefinitionBeatsLaterAlphabeticalDecl verifies that a concrete
// //go:linkname definition in an earlier-sorted package (e.g. "runtime"
// defining sync.runtime_notifyListWait and time.Sleep) is never overwritten
// by a bodyless IsDecl stub in a later-sorted package ("sync", "time") when
// propagating MaySuspend and MaySafepoint facts.
func TestLinknameDefinitionBeatsLaterAlphabeticalDecl(t *testing.T) {
	rt := &goir.RawSummary{
		PkgPath: "runtime",
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.rtPublishLeafFrame", LocalSuspend: true},
			{Sym: "runtime.rtNotifyWait", DirectCalls: []string{"runtime.rtPublishLeafFrame"}},
			{Sym: "sync.runtime_notifyListWait", DirectCalls: []string{"runtime.rtNotifyWait"}},
			{Sym: "time.Sleep", DirectCalls: []string{"runtime.rtPublishLeafFrame"}},
		},
	}
	syncPkg := &goir.RawSummary{
		PkgPath: "sync",
		Funcs: []goir.FuncSummary{
			{Sym: "sync.runtime_notifyListWait", IsDecl: true},
			{Sym: "(*sync.Cond).Wait", DirectCalls: []string{"sync.runtime_notifyListWait"}},
		},
	}
	timePkg := &goir.RawSummary{
		PkgPath: "time",
		Funcs: []goir.FuncSummary{
			{Sym: "time.Sleep", IsDecl: true},
			{Sym: "time.Pause", DirectCalls: []string{"time.Sleep"}},
		},
	}
	mainPkg := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true, DirectCalls: []string{"(*sync.Cond).Wait", "time.Pause"}},
		},
	}

	facts := Analyze([]*goir.RawSummary{mainPkg, timePkg, syncPkg, rt}, PlanOptions{EntryID: "main"})

	for _, sym := range []string{
		"runtime.rtPublishLeafFrame",
		"runtime.rtNotifyWait",
		"sync.runtime_notifyListWait",
		"(*sync.Cond).Wait",
		"time.Sleep",
		"time.Pause",
		"main.main",
	} {
		if !facts.Func(sym).MaySuspend() {
			t.Fatalf("expected %s to have MaySuspend=true (linkname def must beat IsDecl stub)", sym)
		}
	}
}

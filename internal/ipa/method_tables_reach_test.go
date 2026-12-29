package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

// TestNeedsAllMethodTablesRetainsReachablePkgMethodCallees verifies that when
// NeedsAllMethodTables is active (e.g. due to UsesDynamicIfaceAssert), all
// defined methods on reachable packages are marked reachable so their
// cross-package callees (e.g. bytes.Buffer.WriteRune -> unicode/utf8.AppendRune)
// remain linked alongside full UncommonType method tables.
func TestNeedsAllMethodTablesRetainsReachablePkgMethodCallees(t *testing.T) {
	salt := sha256.Sum256([]byte("mt-method-callees-v1"))
	sums := []*goir.RawSummary{
		{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"dep"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "app.main",
					IsRoot:      true,
					DirectCalls: []string{"(*dep.Buf).Write"},
					BoxedTypes:  []string{`*N("dep.Buf")`},
					ReachUses:   goir.ReachUses{UsesDynamicIfaceAssert: true},
				},
			},
		},
		{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"utf8"}},
			Funcs: []goir.FuncSummary{
				{Sym: "(*dep.Buf).Write"},
				{Sym: "(*dep.Buf).WriteRune", DirectCalls: []string{"utf8.AppendRune"}},
				{Sym: "(*dep.Unboxed).Dead"},
			},
		},
		{
			PkgPath: "utf8",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "utf8.AppendRune"},
			},
		},
	}

	pf := Analyze(sums, PlanOptions{EntryID: "app", BuildConfigSalt: salt})
	if !pf.ProgramCaps().NeedsAllMethodTables() {
		t.Fatal("expected NeedsAllMethodTables == true")
	}
	if !pf.Func("(*dep.Buf).WriteRune").Reachable() {
		t.Fatal("expected (*dep.Buf).WriteRune reachable when boxed under NeedsAllMethodTables == true")
	}
	if pf.Func("(*dep.Unboxed).Dead").Reachable() {
		t.Fatal("expected unboxed (*dep.Unboxed).Dead pruned in closed type domain")
	}
	if !pf.Func("utf8.AppendRune").Reachable() {
		t.Fatal("expected utf8.AppendRune reachable via (*dep.Buf).WriteRune")
	}
	if pk, ok := pf.PkgFacts("utf8"); !ok || !pk.Reachable {
		t.Fatalf("expected utf8 package reachable, got (%+v, %v)", pk, ok)
	}
}

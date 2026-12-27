package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestLiveDefinedFuncsPrunesUnreachableNonEntryMain verifies that an
// unreachable <pkgPath>.main function inside a non-entry package (for example
// a `package main` being tested under `llgo test`, where the entry package is
// `<pkgPath>.test`) is NOT forced live by LiveDefinedFuncsForPkg. Retaining it
// causes COFF linkers (lld-link) to reject unresolved linkname references such
// as `main.demo` inside dead `main` bodies.
func TestLiveDefinedFuncsPrunesUnreachableNonEntryMain(t *testing.T) {
	testMainSum := &goir.RawSummary{
		PkgPath: "example.com/linkname.test",
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true, DirectCalls: []string{"example.com/linkname.TestDemo"}},
		},
	}
	underTestSum := &goir.RawSummary{
		PkgPath: "example.com/linkname",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/linkname.TestDemo", DirectCalls: []string{"example.com/linkname.demo"}},
			{Sym: "example.com/linkname.demo"},
			{Sym: "example.com/linkname.main", DirectCalls: []string{"main.demo"}},
		},
	}

	pf := ipa.Analyze([]*goir.RawSummary{testMainSum, underTestSum}, ipa.PlanOptions{
		EntryID: "example.com/linkname.test",
	})

	pkg := goir.NewPackage("example.com/linkname", 8, 8)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	for _, sym := range []string{
		"example.com/linkname.TestDemo",
		"example.com/linkname.demo",
		"example.com/linkname.main",
	} {
		fb := pkg.NewFuncBuilder(sym, voidSig)
		fb.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fb)
	}
	pkg.Freeze()

	live := pf.LiveDefinedFuncsForPkg(pkg, nil)
	if live == nil {
		t.Fatal("expected selective live function set, got nil")
	}
	if !live["example.com/linkname.TestDemo"] || !live["example.com/linkname.demo"] {
		t.Fatalf("expected reachable test/helper functions to remain live: %v", live)
	}
	if live["example.com/linkname.main"] {
		t.Fatalf("unreachable non-entry main function must be pruned, got live=%v", live)
	}
}

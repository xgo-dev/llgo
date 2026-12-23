package ipa

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestPlanAndArtifactInvalidation(t *testing.T) {
	s := &goir.RawSummary{
		PkgPath: "p",
		Funcs:   []goir.FuncSummary{{Sym: "p.Run", DataRefs: []string{"a", "b"}}},
		Reach: &goir.ReachSummary{
			Imports:   []string{"q"},
			InitStmts: []goir.InitStmtSummary{{Pure: true, Defines: []string{"p.x"}}},
		},
	}
	opts := PlanOptions{EntryID: "p", KeepAllSafeStd: []string{"fmt", "io"}}
	deps := map[string][32]byte{"q": {1}, "r": {2}}
	key := func() [32]byte { return PlanKey(deps, s.Digest(), opts) }
	first := key()
	s.Hash[0]++ // Canonical artifact changed, local facts did not.
	s.Funcs[0].DataRefs = []string{"b", "a"}
	opts.KeepAllSafeStd = []string{"io", "fmt"}
	if key() != first {
		t.Fatal("body-only edit or unordered inputs invalidated plan")
	}
	s.Reach.InitStmts[0].Pure = false
	if key() == first {
		t.Fatal("initializer effects did not invalidate plan")
	}
	s.Reach.InitStmts[0].Pure = true
	for _, change := range []func(){
		func() { deps["q"] = [32]byte{3} },
		func() { opts.EntryID = "p.test" },
		func() { opts.KeepAllSafeStd = nil },
		func() { opts.BuildConfigSalt[0]++ },
		func() { s.Funcs[0].InlineCandidate = true },
		func() { s.Funcs[0].InlineBodyHash[0]++ },
	} {
		before := key()
		change()
		if key() == before {
			t.Fatal("plan key ignored changed analysis input")
		}
	}

	p := NewFactsFromSummaries([]*goir.RawSummary{s}, [32]byte{})
	if f, ok := p.PkgFacts("p"); !ok || !f.Reachable || !f.ReachableInit {
		t.Fatal("provisional facts pruned an unproven initializer")
	}
	hash := func() [32]byte { return p.ComputeSliceHash(s, [32]byte{}) }
	for _, change := range []func(){
		func() { p.caps.UsesReflect = true },
		func() { p.caps.UsesDynamicIfaceAssert = true },
		func() { p.caps.RuntimeInitFlags |= goir.UsesArgs },
	} {
		before := hash()
		change()
		if hash() == before {
			t.Fatal("capability ignored by slice hash")
		}
	}
	p.packages["p"] = PkgFacts{}
	base := hash()
	for _, f := range []PkgFacts{
		{Reachable: true}, {ReachableInit: true}, {InitPure: true}, {KeepAllSafeStd: true},
		{InitCalls: []string{"q.init"}}, {PrunedInitStmts: []uint32{1}},
	} {
		p.packages["p"] = f
		if hash() == base {
			t.Fatalf("slice hash ignored %+v", f)
		}
	}
	f, _ := p.PkgFacts("p")
	f.PrunedInitStmts[0] = 99
	if p.packages["p"].PrunedInitStmts[0] != 1 {
		t.Fatal("mutable init indices escaped")
	}
	if !p.ProgramCaps().NeedsAllMethodTables() {
		t.Fatal("reflection requires method tables")
	}
}

func TestReachSummaryOwnership(t *testing.T) {
	p := goir.NewPackage("p", 8, 8)
	s := &goir.RawSummary{Reach: &goir.ReachSummary{InitStmts: []goir.InitStmtSummary{{Refs: []string{"g"}}}}, Funcs: []goir.FuncSummary{{DataRefs: []string{"x"}}}}
	p.SetSummary(s)
	before := p.Summary().Digest()
	s.Reach.InitStmts[0].Refs[0] = "h"
	p.Summary().Funcs[0].DataRefs[0] = "y"
	if p.Summary().Digest() != before {
		t.Fatal("stored summary changed through caller alias")
	}
}

func TestUnconsumedPackageEditKeepsSlice(t *testing.T) {
	a := &goir.RawSummary{PkgPath: "a", Reach: &goir.ReachSummary{}}
	b := &goir.RawSummary{PkgPath: "b", Reach: &goir.ReachSummary{}}
	summaries := []*goir.RawSummary{a, b}
	salt := [32]byte{}
	before := NewFactsFromSummaries(summaries, salt).SliceHash("a")
	digest := b.Digest()
	b.Reach.AsmRefs = []string{"b.helper"}
	if b.Digest() == digest || NewFactsFromSummaries(summaries, salt).SliceHash("a") != before {
		t.Fatal("unconsumed fact must change plan input while preserving a's object assumptions")
	}
}

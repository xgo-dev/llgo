package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestSummaryOnlyFactsParamCallMayRecoverConservative verifies that
// NewFactsFromSummaries conservatively marks functions with ParamCallMask != 0
// (e.g. `func (E) M(cb func()) { cb() }`) as MayRecover() == true so Stage 4
// inlining never inlines them into transparent EH wrappers like $mval.
func TestSummaryOnlyFactsParamCallMayRecoverConservative(t *testing.T) {
	sum := &goir.RawSummary{
		PkgPath: "example.com/paramcb",
		Funcs: []goir.FuncSummary{
			{
				Sym:           "(example.com/paramcb.E).CallCB",
				ParamCallMask: 1 << 1,
			},
			{
				Sym: "example.com/paramcb.PureLeaf",
			},
		},
	}
	pf := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{})
	if !pf.Func("(example.com/paramcb.E).CallCB").MayRecover() {
		t.Fatal("summary-only facts must conservatively mark ParamCallMask != 0 function as MayRecover() == true")
	}
	if pf.Func("example.com/paramcb.PureLeaf").MayRecover() {
		t.Fatal("pure leaf without ParamCallMask/LocalRecover should stay MayRecover() == false")
	}
}

// TestSummaryOnlyFactsPrefersDefinitionOverDecl verifies that a bodyless
// declaration (e.g. //go:linkname in a 3rd package) never overwrites a defined
// function's facts (MaySuspend, MaySafepoint, MayPanic, MayRecover), direct
// caller propagation, or stored pf.SliceHash(callerPkg) / ComputeSliceHash
// across all 3 summary orderings: def-only, decl-before-def, and def-before-decl.
func TestSummaryOnlyFactsPrefersDefinitionOverDecl(t *testing.T) {
	const (
		targetSym = "(example.com/defpkg.T).M"
		callerPkg = "example.com/callerpkg"
		callerSym = "example.com/callerpkg.Run"
	)
	defSum := &goir.RawSummary{
		PkgPath: "example.com/defpkg",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{{
			Sym:           targetSym,
			LocalSuspend:  true,
			LocalMayPanic: true,
			ParamCallMask: 1 << 1,
		}},
	}
	declSum := &goir.RawSummary{
		PkgPath: "example.com/declpkg",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{{
			Sym:    targetSym,
			IsDecl: true,
		}},
	}
	callerSum := &goir.RawSummary{
		PkgPath: callerPkg,
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{{
			Sym:         callerSym,
			DirectCalls: []string{targetSym},
		}},
	}

	type fourFacts struct {
		susp, sp, pan, rec bool
	}
	readFacts := func(pf *ipa.ProgramFacts, sym string) fourFacts {
		ff := pf.Func(sym)
		return fourFacts{
			susp: ff.MaySuspend(),
			sp:   ff.MaySafepoint(),
			pan:  ff.MayPanic(),
			rec:  ff.MayRecover(),
		}
	}

	salt := [32]byte{1, 2, 3, 4}
	pfDefOnly := ipa.NewFactsFromSummaries([]*goir.RawSummary{defSum, callerSum}, salt)
	pfDeclBeforeDef := ipa.NewFactsFromSummaries([]*goir.RawSummary{declSum, defSum, callerSum}, salt)
	pfDefBeforeDecl := ipa.NewFactsFromSummaries([]*goir.RawSummary{defSum, declSum, callerSum}, salt)

	wantTarget := fourFacts{susp: true, sp: true, pan: true, rec: true}
	wantCaller := fourFacts{susp: true, sp: true, pan: true, rec: true}
	baseStoredHash := pfDefOnly.SliceHash(callerPkg)
	baseComputedHash := pfDefOnly.ComputeSliceHash(callerSum, salt)
	if baseStoredHash == ([32]byte{}) {
		t.Fatal("def_only SliceHash(callerpkg) is unexpectedly zero")
	}
	if baseStoredHash != baseComputedHash {
		t.Fatalf("def_only SliceHash %x != ComputeSliceHash %x", baseStoredHash, baseComputedHash)
	}

	for _, tc := range []struct {
		name string
		pf   *ipa.ProgramFacts
	}{
		{"def_only", pfDefOnly},
		{"decl_before_def", pfDeclBeforeDef},
		{"def_before_decl", pfDefBeforeDecl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readFacts(tc.pf, targetSym); got != wantTarget {
				t.Fatalf("%s target facts = %+v, want %+v", tc.name, got, wantTarget)
			}
			if got := readFacts(tc.pf, callerSym); got != wantCaller {
				t.Fatalf("%s caller facts = %+v, want %+v", tc.name, got, wantCaller)
			}
			if gotStored := tc.pf.SliceHash(callerPkg); gotStored != baseStoredHash {
				t.Fatalf("%s caller SliceHash diverged: got %x, want %x", tc.name, gotStored, baseStoredHash)
			}
			if gotHash := tc.pf.ComputeSliceHash(callerSum, salt); gotHash != baseComputedHash {
				t.Fatalf("%s caller ComputeSliceHash diverged: got %x, want %x", tc.name, gotHash, baseComputedHash)
			}
		})
	}
}

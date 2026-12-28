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

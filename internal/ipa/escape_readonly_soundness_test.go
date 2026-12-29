package ipa

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestCrossPackageReadOnlyParamSoundness(t *testing.T) {
	dep := &goir.RawSummary{
		PkgPath: "dep",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym: "dep.ReadVal",
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b1,
					ReadOnlyParamMask: 0b1,
				},
			},
			{
				Sym: "dep.MutateVal",
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b1,
					ReadOnlyParamMask: 0b0,
				},
			},
			{
				Sym: "dep.LeakVal",
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b0,
					ReadOnlyParamMask: 0b1, // Even if a callee summary claims RO while escaping, caller must clear RO.
				},
			},
			{
				Sym: "dep.ReturnField",
				Escape: goir.LocalEscape{
					NoEscapeParamMask:      0b1,
					ReadOnlyParamMask:      0b1,
					ContentEscapeParamMask: 0b1,
				},
			},
			{
				Sym: "dep.Identity",
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b1,
					ReadOnlyParamMask: 0b1,
					RetAliasParamMask: 0b1,
					RetSlotParamMasks: []uint64{0b1},
				},
			},
		},
	}

	app := &goir.RawSummary{
		PkgPath: "app",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"dep"}},
		Funcs: []goir.FuncSummary{
			// Local struct &S{P: x} passed to cross-pkg mutating callee (ArgElemParamMasks).
			{
				Sym:         "app.LocalStructMutate",
				IsRoot:      true,
				DirectCalls: []string{"dep.MutateVal"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:            "dep.MutateVal",
						ArgElemParamMasks: []uint64{0b1},
					}},
				},
			},
			// Local struct &S{P: x} passed to cross-pkg read-only callee (positive control).
			{
				Sym:         "app.LocalStructReadOnly",
				IsRoot:      true,
				DirectCalls: []string{"dep.ReadVal"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:            "dep.ReadVal",
						ArgElemParamMasks: []uint64{0b1},
					}},
				},
			},
			// Local struct &S{P: x} passed to unknown/unresolved callee.
			{
				Sym:    "app.LocalStructUnknown",
				IsRoot: true,
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:            "missing.Sink",
						ArgElemParamMasks: []uint64{0b1},
					}},
				},
			},
			// Double pointer **int deref passed to cross-pkg mutating callee (ArgDerefParamMasks).
			{
				Sym:         "app.DoublePtrMutate",
				IsRoot:      true,
				DirectCalls: []string{"dep.MutateVal"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:             "dep.MutateVal",
						ArgDerefParamMasks: []uint64{0b1},
					}},
				},
			},
			// Double pointer **int deref passed to cross-pkg read-only callee (positive control).
			{
				Sym:         "app.DoublePtrReadOnly",
				IsRoot:      true,
				DirectCalls: []string{"dep.ReadVal"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:             "dep.ReadVal",
						ArgDerefParamMasks: []uint64{0b1},
					}},
				},
			},
			// Double pointer **int deref passed to unknown callee.
			{
				Sym:    "app.DoublePtrUnknown",
				IsRoot: true,
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:             "missing.Sink",
						ArgDerefParamMasks: []uint64{0b1},
					}},
				},
			},
			// Direct param passed to escaping callee must clear ReadOnly.
			{
				Sym:         "app.DirectLeak",
				IsRoot:      true,
				DirectCalls: []string{"dep.LeakVal"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:        "dep.LeakVal",
						ArgParamMasks: []uint64{0b1},
					}},
				},
			},
			// Content-escaping callee (e.g. ReturnField) must clear ReadOnly on direct, elem, and deref args.
			{
				Sym:         "app.DirectContentEscape",
				IsRoot:      true,
				DirectCalls: []string{"dep.ReturnField"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:        "dep.ReturnField",
						ArgParamMasks: []uint64{0b1},
					}},
				},
			},
			{
				Sym:         "app.ElemContentEscape",
				IsRoot:      true,
				DirectCalls: []string{"dep.ReturnField"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:            "dep.ReturnField",
						ArgElemParamMasks: []uint64{0b1},
					}},
				},
			},
			// Identity returning elem/deref where caller mutates the return value.
			{
				Sym:         "app.ElemRetMutated",
				IsRoot:      true,
				DirectCalls: []string{"dep.Identity"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:            "dep.Identity",
						ArgElemParamMasks: []uint64{0b1},
						RetMutated:        true,
					}},
				},
			},
			{
				Sym:         "app.DerefRetMutated",
				IsRoot:      true,
				DirectCalls: []string{"dep.Identity"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:             "dep.Identity",
						ArgDerefParamMasks: []uint64{0b1},
						RetMutated:         true,
					}},
				},
			},
			// Pure forwarding of dep.Identity keeps ReadOnly and records RetAlias.
			{
				Sym:         "app.WrapIdentity",
				IsRoot:      true,
				DirectCalls: []string{"dep.Identity"},
				Escape: goir.LocalEscape{
					BaseNoEscapeMask: 0b1,
					BaseReadOnlyMask: 0b1,
					CallEdges: []goir.EscapeCallEdge{{
						Callee:        "dep.Identity",
						ArgParamMasks: []uint64{0b1},
						RetSlotMask:   0b1,
					}},
				},
			},
		},
	}

	pf := Analyze([]*goir.RawSummary{dep, app}, PlanOptions{EntryID: "app"})

	check := func(sym string, wantEsc, wantRO, wantRet bool) {
		t.Helper()
		es := pf.Func(sym).Escape()
		if !es.Known() {
			t.Fatalf("%s missing EscapeSummary", sym)
		}
		if es.ParamEscapes(0) != wantEsc || es.ParamReadOnly(0) != wantRO || es.ParamAliasesReturn(0) != wantRet {
			t.Fatalf("%s: got (esc=%v, ro=%v, ret=%v), want (esc=%v, ro=%v, ret=%v)",
				sym, es.ParamEscapes(0), es.ParamReadOnly(0), es.ParamAliasesReturn(0), wantEsc, wantRO, wantRet)
		}
	}

	check("app.LocalStructMutate", false, false, false)
	check("app.LocalStructReadOnly", false, true, false)
	check("app.LocalStructUnknown", true, false, false)
	check("app.DoublePtrMutate", false, false, false)
	check("app.DoublePtrReadOnly", false, true, false)
	check("app.DoublePtrUnknown", false, false, false)
	check("app.DirectLeak", true, false, false)
	check("app.DirectContentEscape", false, false, false)
	check("app.ElemContentEscape", true, false, false)
	check("app.ElemRetMutated", false, false, false)
	check("app.DerefRetMutated", false, false, false)
	check("app.WrapIdentity", false, true, true)
}

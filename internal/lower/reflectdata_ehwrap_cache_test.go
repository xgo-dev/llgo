package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestReflectdataExternalMayRecoverCacheSoundness verifies that Stage 6
// reflectdata does NOT depend on an external method's IPA MayRecover() fact
// when synthesizing rtti.thunk.* for a boxing-only package, so two builds whose
// external callee differs in MayRecover() produce identical thunk LIR and never
// collide on a stale cached object file.
func TestReflectdataExternalMayRecoverCacheSoundness(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	buildPkg := func() *goir.Package {
		p := goir.NewPackage("example.com/boxer", 8, 8)
		i64T := p.AddBasicType(goir.TypeInt64)
		methSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		extStruct := p.AddStructType("example.com/ext.Box", []goir.FieldDesc{
			{Name: "X", TypeID: i64T},
			{Name: "Y", TypeID: i64T},
		})
		ifaceT := p.AddInterfaceType("example.com/boxer.MIface", []goir.MethodDesc{
			{Name: "M", SigID: methSig},
		})

		// External method declaration (not defined in example.com/boxer).
		extMethodSig := p.AddFuncType([]goir.TypeID{extStruct}, nil, directive.CallConvGo, false)
		p.NewFunc("(example.com/ext.Box).M", extMethodSig)

		// Boxer function: only boxes ext.Box into MIface (never calls M directly).
		boxSig := p.AddFuncType([]goir.TypeID{extStruct}, []goir.TypeID{ifaceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/boxer.BoxIt", boxSig)
		b0 := fb.AddBlock()
		p0 := fb.Param(0)
		m0 := fb.InitMem()
		v, _ := fb.Block(b0).AddMemOp(goir.OpMakeIface, m0, 0, 0, ifaceT, []goir.TypeID{ifaceT}, p0)
		fb.SetBlock(b0, goir.Ret(v[0].ID()))
		p.AddFunc(fb)

		if err := p.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		return p
	}

	pkg := buildPkg()
	hasEHWrap := func(localRecover bool) (bool, lir.FuncAttr) {
		extSum := &goir.RawSummary{
			PkgPath: "example.com/ext",
			Funcs: []goir.FuncSummary{{
				Sym:          "(example.com/ext.Box).M",
				LocalRecover: localRecover,
			}},
		}
		pf := ipa.NewFactsFromSummaries([]*goir.RawSummary{pkg.Summary(), extSum}, [32]byte{})
		cgu, err := lower.Run(pkg, pf, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run(localRecover=%v): %v", localRecover, err)
		}
		thunk := cgu.Func("rtti.thunk.(example.com/ext.Box).M")
		if thunk == nil {
			t.Fatalf("missing rtti.thunk.(example.com/ext.Box).M (localRecover=%v)", localRecover)
		}
		for bi := range thunk.NumBlocks() {
			b := thunk.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := thunk.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && v.AuxSym == "runtime.ehEnterWrap" {
					return true, thunk.Spec.Attr
				}
			}
		}
		return false, thunk.Spec.Attr
	}

	wrapFalse, attrFalse := hasEHWrap(false)
	wrapTrue, attrTrue := hasEHWrap(true)
	if wrapFalse || wrapTrue {
		t.Fatalf("rtti.thunk must omit obsolete ehEnterWrap(4) under Return-Flag EH (false=%v, true=%v)", wrapFalse, wrapTrue)
	}
	if attrFalse != attrTrue || attrFalse&lir.AttrWrapper == 0 {
		t.Fatalf("external boxed rtti.thunk attrs must be identical and retain AttrWrapper regardless of external MayRecover (false=%#x, true=%#x)", attrFalse, attrTrue)
	}
}

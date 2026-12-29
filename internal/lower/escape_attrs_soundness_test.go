package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerEscapeAttrsDerivedFactsAndReturnedPtr(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	p := goir.NewPackage("example.com/attrsound", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)

	// 1. Identity(ptr) -> ptr: RetAliasParamMask=1 must NOT emit ParamNoCapture.
	idSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fbID := p.NewFuncBuilder("example.com/attrsound.Identity", idSig)
	bID := fbID.NewBlock()
	bID.Set(goir.Ret(fbID.Param(0)))
	p.AddFunc(fbID)

	// 2. ReadOnly(ptr) -> int64: non-escaping, non-returned read-only ptr gets both attrs.
	roSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbRO := p.NewFuncBuilder("example.com/attrsound.ReadOnly", roSig)
	bRO := fbRO.NewBlock()
	lv := bRO.AddOp(goir.OpLoad, i64, fbRO.InitMem(), 0, 0, 0, fbRO.Param(0))
	bRO.Set(goir.Ret(lv.ID()))
	p.AddFunc(fbRO)

	// 3. Simulated unboxed defer callee whose signature shifted to (dst *int64, src *int64),
	// while frozen IPA ProgramFacts still holds stale pre-unbox Escape{NoEscape:1, ReadOnly:1}.
	// DerivedFuncFacts overrides with {NoEscape:0b11, ReadOnly:0b10} so param 0 is NOT readonly.
	shiftSig := p.AddFuncType([]goir.TypeID{ptrI64, ptrI64}, nil, directive.CallConvGo, false)
	fbShift := p.NewFuncBuilder("example.com/attrsound.Caller$func1", shiftSig)
	bShift := fbShift.NewBlock()
	srcVal := bShift.AddOp(goir.OpLoad, i64, fbShift.InitMem(), 0, 0, 0, fbShift.Param(1))
	_, _ = bShift.AddMemOp(goir.OpStore, fbShift.InitMem(), 0, 0, 0, nil, fbShift.Param(0), srcVal.ID())
	bShift.Set(goir.Ret())
	p.AddFunc(fbShift)

	p.SetDerivedFuncFacts("example.com/attrsound.Caller$func1", goir.DerivedFuncFacts{
		HasEscape: true,
		Escape: goir.LocalEscape{
			NoEscapeParamMask: 0b11,
			ReadOnlyParamMask: 0b10,
		},
	})

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/attrsound",
		Funcs: []goir.FuncSummary{
			{
				Sym:    "example.com/attrsound.Identity",
				IsRoot: true,
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b1,
					ReadOnlyParamMask: 0b1,
					RetAliasParamMask: 0b1,
					RetSlotParamMasks: []uint64{0b1},
				},
			},
			{
				Sym:    "example.com/attrsound.ReadOnly",
				IsRoot: true,
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b1,
					ReadOnlyParamMask: 0b1,
				},
			},
			{
				Sym:    "example.com/attrsound.Caller$func1",
				IsRoot: true,
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b01,
					ReadOnlyParamMask: 0b01,
				},
			},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/attrsound"})

	cgu, err := lower.Run(p, facts, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	findFunc := func(sym string) *lir.Func {
		t.Helper()
		for _, fn := range cgu.Funcs {
			if fn.Spec.Sym == sym {
				return fn
			}
		}
		t.Fatalf("missing lowered func %s", sym)
		return nil
	}

	idFn := findFunc("example.com/attrsound.Identity")
	if idFn.Spec.Sig.Params[0].IsNoCapture() {
		t.Fatalf("Identity returning param 0 must NOT set ParamNoCapture, got attr=%v", idFn.Spec.Sig.Params[0].Attr)
	}
	if !idFn.Spec.Sig.Params[0].IsReadOnly() {
		t.Fatalf("Identity only reading/returning param 0 should retain ParamReadOnly, got attr=%v", idFn.Spec.Sig.Params[0].Attr)
	}

	roFn := findFunc("example.com/attrsound.ReadOnly")
	if !roFn.Spec.Sig.Params[0].IsNoCapture() || !roFn.Spec.Sig.Params[0].IsReadOnly() {
		t.Fatalf("ReadOnly must set ParamNoCapture|ParamReadOnly, got attr=%v", roFn.Spec.Sig.Params[0].Attr)
	}

	shiftFn := findFunc("example.com/attrsound.Caller$func1")
	if !shiftFn.Spec.Sig.Params[0].IsNoCapture() || shiftFn.Spec.Sig.Params[0].IsReadOnly() {
		t.Fatalf("unboxed defer callee param 0 (mutated capture) must be NoCapture without ReadOnly, got attr=%v", shiftFn.Spec.Sig.Params[0].Attr)
	}
	if !shiftFn.Spec.Sig.Params[1].IsNoCapture() || !shiftFn.Spec.Sig.Params[1].IsReadOnly() {
		t.Fatalf("unboxed defer callee param 1 (read-only arg) must be NoCapture|ReadOnly, got attr=%v", shiftFn.Spec.Sig.Params[1].Attr)
	}
}

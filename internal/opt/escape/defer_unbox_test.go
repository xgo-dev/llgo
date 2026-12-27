package escape_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestUnboxDeferOnlyClosureAndDerivedFacts(t *testing.T) {
	p := goir.NewPackage("example.com/defub", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	ptrBool := p.AddPointerType(boolT)
	cloSig := p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	envT := p.AddStructType("example.com/defub.env", []goir.FieldDesc{
		{Name: "flag", TypeID: ptrBool, Offset: 0},
		{Name: "val", TypeID: ptrI64, Offset: 8},
	})
	ptrEnv := p.AddPointerType(envT)

	// Single-use deferred closure body reading env[0] and env[1] plus original param 0.
	fbBody := p.NewFuncBuilder("example.com/defub.Caller$func1", cloSig)
	cb0 := fbBody.NewBlock()
	env := cb0.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	f0 := cb0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrBool), ssa.NoValue, 0, 0, 0, env.ID())
	pFlag := cb0.AddOp(goir.OpLoad, ptrBool, fbBody.InitMem(), 0, 0, 0, f0.ID())
	f1 := cb0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 1, 0, 0, env.ID())
	pVal := cb0.AddOp(goir.OpLoad, ptrI64, fbBody.InitMem(), 0, 0, 0, f1.ID())
	_ = cb0.AddOp(goir.OpLoad, boolT, fbBody.InitMem(), 0, 0, 0, pFlag.ID())
	_, _ = cb0.AddMemOp(goir.OpStore, fbBody.InitMem(), 0, 0, 0, nil, pVal.ID(), fbBody.Param(0))
	cb0.Set(goir.Ret())
	p.AddFunc(fbBody)
	symBody := p.AddSymbol("example.com/defub.Caller$func1")

	// Shared closure body also returned from SharedCaller (must NOT unbox).
	fbShared := p.NewFuncBuilder("example.com/defub.Shared$func1", cloSig)
	sb0 := fbShared.NewBlock()
	senv := sb0.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	sf0 := sb0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrBool), ssa.NoValue, 0, 0, 0, senv.ID())
	_ = sb0.AddOp(goir.OpLoad, ptrBool, fbShared.InitMem(), 0, 0, 0, sf0.ID())
	sb0.Set(goir.Ret())
	p.AddFunc(fbShared)
	symShared := p.AddSymbol("example.com/defub.Shared$func1")

	fbCaller := p.NewFuncBuilder("example.com/defub.Caller", p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false))
	b0 := fbCaller.NewBlock()
	flagCell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fbCaller.InitMem(), 0, 0, boolT, []goir.TypeID{ptrBool})
	valCell, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	clo, m3 := b0.AddMemOp(goir.OpMakeClosure, m2.ID(), 0, symBody, 0, []goir.TypeID{cloSig}, flagCell[0].ID(), valCell[0].ID())
	_, m4 := b0.AddMemOp(goir.OpDeferPush, m3.ID(), 0, symBody, 0, nil, clo[0].ID(), fbCaller.Param(0))
	_, _ = b0.AddMemOp(goir.OpDeferRun, m4.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret())
	p.AddFunc(fbCaller)

	fbSharedCaller := p.NewFuncBuilder("example.com/defub.Shared", p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{cloSig}, directive.CallConvGo, false))
	sb := fbSharedCaller.NewBlock()
	sfCell, sm1 := sb.AddMemOp(goir.OpHeapAlloc, fbSharedCaller.InitMem(), 0, 0, boolT, []goir.TypeID{ptrBool})
	svCell, sm2 := sb.AddMemOp(goir.OpHeapAlloc, sm1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	sclo, sm3 := sb.AddMemOp(goir.OpMakeClosure, sm2.ID(), 0, symShared, 0, []goir.TypeID{cloSig}, sfCell[0].ID(), svCell[0].ID())
	_, sm4 := sb.AddMemOp(goir.OpDeferPush, sm3.ID(), 0, symShared, 0, nil, sclo[0].ID(), fbSharedCaller.Param(0))
	_, _ = sb.AddMemOp(goir.OpDeferRun, sm4.ID(), 0, 0, 0, nil)
	sb.Set(goir.Ret(sclo[0].ID()))
	p.AddFunc(fbSharedCaller)

	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/defub",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/defub.Caller", IsRoot: true, DirectCalls: []string{"example.com/defub.Caller$func1"}},
			{Sym: "example.com/defub.Shared", IsRoot: true, DirectCalls: []string{"example.com/defub.Shared$func1"}},
			{
				Sym: "example.com/defub.Caller$func1",
				Escape: goir.LocalEscape{
					NoEscapeParamMask:    1,
					ReadOnlyParamMask:    1,
					EnvFieldNoEscapeMask: 0b11,
				},
			},
			{
				Sym:    "example.com/defub.Shared$func1",
				Escape: goir.LocalEscape{EnvFieldNoEscapeMask: 0b11},
			},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/defub"})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	caller := work.Func("example.com/defub.Caller")
	if strings.Contains(caller.String(), "MakeClosure") || strings.Contains(caller.String(), "HeapAlloc") {
		t.Fatalf("expected Caller defer closure unboxed and captures stack-allocated:\n%s", caller.String())
	}
	body := work.Func("example.com/defub.Caller$func1")
	if body.Sig().NumParams() != 3 || strings.Contains(body.String(), "ClosureEnv") {
		t.Fatalf("expected Caller$func1 unboxed to 3 params without ClosureEnv:\n%s", body.String())
	}
	df, ok := work.DerivedFuncFacts("example.com/defub.Caller$func1")
	if !ok || df.MaySuspend || !df.HasEscape {
		t.Fatalf("unexpected DerivedFuncFacts: ok=%v df=%+v", ok, df)
	}
	if df.Escape.NoEscapeParamMask != 0b111 || df.Escape.ReadOnlyParamMask != 0b100 {
		t.Fatalf("unexpected shifted escape masks: %+v", df.Escape)
	}

	shared := work.Func("example.com/defub.Shared")
	if !strings.Contains(shared.String(), "MakeClosure") {
		t.Fatalf("Shared closure also returned must NOT be unboxed:\n%s", shared.String())
	}
	if work.Func("example.com/defub.Shared$func1").Sig().NumParams() != 1 {
		t.Fatalf("Shared$func1 signature must remain unchanged")
	}
}

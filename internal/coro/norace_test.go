package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCoroCompanionsInheritPolicyNoRace(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cleanSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	cfb := pkg.NewFuncBuilder("demo.cleanup", cleanSig)
	cfb.AddPolicy(goir.PolicyNoRace)
	cb := cfb.NewBlock()
	cb.Set(goir.Ret())
	pkg.AddFunc(cfb)

	fb := pkg.NewFuncBuilder("demo.NoRaceSuspend", sig)
	fb.AddPolicy(goir.PolicyNoRace)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, pkg.AddSymbol("demo.cleanup"), 0, nil)
	recvRes, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	_, m3 := b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
	_ = m3
	b0.Set(goir.Ret(recvRes[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.cleanup", IsNoRace: true},
		goir.FuncSummary{Sym: "demo.NoRaceSuspend", LocalSuspend: true, IsNoRace: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}

	var sawResume, sawUnwind bool
	for fi := range out.NumFuncs() {
		fn := out.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		if fn.IsCoroResume() {
			sawResume = true
			if !fn.IsNoRace() {
				t.Errorf("%s lost PolicyNoRace", fn.Sym())
			}
		}
		if fn.IsCoroResumeUnwind() {
			sawUnwind = true
			if !fn.IsNoRace() {
				t.Errorf("%s lost PolicyNoRace", fn.Sym())
			}
		}
	}
	if !sawResume {
		t.Fatal("expected synthesized $resume companion")
	}
	if !sawUnwind {
		t.Fatal("expected synthesized $resumeUnwind companion")
	}
	_ = ssa.NoValue
}

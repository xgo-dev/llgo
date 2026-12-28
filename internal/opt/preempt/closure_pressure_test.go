package preempt_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildClosureLoopPkg(t *testing.T, spinExternal bool) *goir.Package {
	t.Helper()
	p := goir.NewPackage("example.com/cloloop", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	envT := p.AddStructType("example.com/cloloop.env", []goir.FieldDesc{
		{Name: "p", TypeID: ptrI64, Offset: 0},
	})
	ptrEnv := p.AddPointerType(envT)
	ptrPtrI64 := p.AddPointerType(ptrI64)

	fb := p.NewFuncBuilder("example.com/cloloop.Run$func1", p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false))
	b0, bHdr, bBody, bExit := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
	env := b0.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	f0 := b0.AddOp(goir.OpFieldAddr, ptrPtrI64, ssa.NoValue, 0, 0, 0, env.ID())
	cell := b0.AddOp(goir.OpLoad, ptrI64, fb.InitMem(), 0, 0, 0, f0.ID())
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bHdr.BlockID()))

	iPhi := bHdr.AddPhi(i64, c0.ID())
	mPhi := bHdr.AddPhi(p.MemType(), fb.InitMem())
	if spinExternal {
		val := bHdr.AddOp(goir.OpLoad, i64, mPhi.ID(), 0, 0, 0, cell.ID())
		cond := bHdr.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, val.ID(), c0.ID())
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))
	} else {
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), fb.Param(0))
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))
	}

	nextI := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
	bBody.Set(goir.Plain(bHdr.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: nextI.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: mPhi.ID()},
	))
	bExit.Set(goir.Ret())
	p.AddFunc(fb)
	p.Freeze()
	return p
}

func TestClosureEnvNoEscapeStackPressurePreemptPoll(t *testing.T) {
	// 1. Finite non-spin closure gets LoopsNoSuspend=true and FlagNonBlock poll
	//    regardless of stack-allocation pressure.
	pFinite := buildClosureLoopPkg(t, false)
	fn := pFinite.Func("example.com/cloloop.Run$func1")
	noEsc := goir.LocalEscape{EnvFieldNoEscapeMask: 1}
	if !goir.FuncLoopsNoSuspend(fn, noEsc, nil) {
		t.Fatal("finite closure with non-escaping pointer env field must satisfy FuncLoopsNoSuspend")
	}
	if !goir.FuncLoopsNoSuspend(fn, goir.LocalEscape{EnvFieldNoEscapeMask: 0}, nil) {
		t.Fatal("finite non-spin closure must satisfy FuncLoopsNoSuspend even without stack alloc pressure")
	}

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/cloloop",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/cloloop.Run$func1",
				IsRoot:         true,
				HasLoop:        true,
				LoopsNoSuspend: true,
				Escape:         noEsc,
				ReachUses:      goir.ReachUses{RuntimeInit: goir.UsesGoSpawn},
			},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/cloloop", EnableLoopPreempt: true})

	work := pFinite.Derive()
	if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run finite: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify finite: %v", err)
	}
	outFn := work.Func("example.com/cloloop.Run$func1")
	suspPolls, nonBlockPolls := 0, 0
	for bi := range outFn.NumBlocks() {
		b := outFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPreemptCheck {
				if v.HasFlag(goir.FlagNonBlock) {
					nonBlockPolls++
				} else {
					suspPolls++
				}
			}
		}
	}
	if suspPolls != 0 || nonBlockPolls == 0 {
		t.Fatalf("finite non-escaping closure: suspPolls=%d nonBlockPolls=%d, want 0 and >0:\n%s", suspPolls, nonBlockPolls, outFn.String())
	}

	// 2. Spin-waiting closure polling external state MUST keep suspending poll.
	pSpin := buildClosureLoopPkg(t, true)
	spinFn := pSpin.Func("example.com/cloloop.Run$func1")
	if goir.FuncLoopsNoSuspend(spinFn, noEsc, nil) {
		t.Fatal("spin-waiting closure polling external state must NOT satisfy FuncLoopsNoSuspend")
	}
}

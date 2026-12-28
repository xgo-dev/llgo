package devirtualize_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestMaySuspendWithStaticParamsHonorsLoopPreempt(t *testing.T) {
	p := goir.NewPackage("example.com/devpreempt", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64T)
	sigFinite := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)
	sigSpin := p.AddFuncType([]goir.TypeID{ptrI64}, nil, 0, false)

	// Finite counted loop: non-spinning, stays MaySuspend == false via FlagNonBlock poll.
	fb := p.NewFuncBuilder("example.com/devpreempt.FiniteLoopFn", sigFinite)
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bExit := fb.AddBlock()
	_ = fb.InitMem()
	n := fb.Param(0)
	c0 := fb.AddConstInt(b0, i64T, 0)
	c1 := fb.AddConstInt(b0, i64T, 1)
	fb.SetBlock(b0, goir.Plain(bHdr))
	iPhi := fb.AddPhi(bHdr, i64T, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, n)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))
	iNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr, goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()}))
	fb.SetBlock(bExit, goir.Ret(iPhi))
	p.AddFunc(fb)

	// External spin-wait loop (`for *flag == 0 {}`): requires suspending poll when LoopPreemptActive.
	sfb := p.NewFuncBuilder("example.com/devpreempt.SpinLoopFn", sigSpin)
	sb0 := sfb.AddBlock()
	sbHdr := sfb.AddBlock()
	sbBody := sfb.AddBlock()
	sbExit := sfb.AddBlock()
	initMem := sfb.InitMem()
	flagPtr := sfb.Param(0)
	sc0 := sfb.AddConstInt(sb0, i64T, 0)
	sfb.SetBlock(sb0, goir.Plain(sbHdr))
	mPhi := sfb.AddPhi(sbHdr, p.MemType(), initMem)
	lv := sfb.Block(sbHdr).AddOp(goir.OpLoad, i64T, mPhi, 0, 0, 0, flagPtr)
	scond := sfb.Block(sbHdr).AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, lv.ID(), sc0)
	sfb.SetBlock(sbHdr, goir.If(scond.ID(), sbBody, sbExit))
	sfb.SetBlock(sbBody, goir.Plain(sbHdr, goir.PhiIncoming{Phi: mPhi, Value: mPhi}))
	sfb.SetBlock(sbExit, goir.Ret())
	p.AddFunc(sfb)

	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	sum := p.Summary()
	for i := range sum.Funcs {
		sum.Funcs[i].IsRoot = true
		sum.Funcs[i].RuntimeInit |= goir.UsesConcurrency | goir.UsesGoSpawn
	}
	factsOn := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:           "example.com/devpreempt",
		EnableLoopPreempt: true,
	})
	if devirtualize.MaySuspendWithStaticParams(p.Func("example.com/devpreempt.FiniteLoopFn"), nil, factsOn) {
		t.Fatal("expected MaySuspendWithStaticParams == false for finite counted loop")
	}
	if !devirtualize.MaySuspendWithStaticParams(p.Func("example.com/devpreempt.SpinLoopFn"), nil, factsOn) {
		t.Fatal("expected MaySuspendWithStaticParams == true for spin-wait loop when LoopPreemptActive == true")
	}

	factsOff := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:           "example.com/devpreempt",
		EnableLoopPreempt: false,
	})
	if devirtualize.MaySuspendWithStaticParams(p.Func("example.com/devpreempt.SpinLoopFn"), nil, factsOff) {
		t.Fatal("expected MaySuspendWithStaticParams == false for spin loop when LoopPreemptActive == false")
	}
}

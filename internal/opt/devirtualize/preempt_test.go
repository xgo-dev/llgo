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
	sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)

	fb := p.NewFuncBuilder("example.com/devpreempt.LoopFn", sig)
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
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	sum := p.Summary()
	sum.Funcs[0].IsRoot = true
	sum.Funcs[0].RuntimeInit |= goir.UsesConcurrency | goir.UsesGoSpawn
	factsOn := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:           "example.com/devpreempt",
		EnableLoopPreempt: true,
	})
	if !devirtualize.MaySuspendWithStaticParams(p.Func("example.com/devpreempt.LoopFn"), nil, factsOn) {
		t.Fatal("expected MaySuspendWithStaticParams == true for loop function when LoopPreemptActive == true")
	}

	factsOff := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:           "example.com/devpreempt",
		EnableLoopPreempt: false,
	})
	if devirtualize.MaySuspendWithStaticParams(p.Func("example.com/devpreempt.LoopFn"), nil, factsOff) {
		t.Fatal("expected MaySuspendWithStaticParams == false for pure loop when LoopPreemptActive == false")
	}
}

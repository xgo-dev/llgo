package devirtualize

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestRemapRebuiltValueRestrictsNoValueToPrunedOrElided(t *testing.T) {
	p := goir.NewPackage("example.com/remap", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	f64T := p.AddBasicType(goir.TypeFloat64)
	boolT := p.AddBasicType(goir.TypeBool)
	anyT := p.AddInterfaceType("", nil)

	sig := p.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/remap.F", sig)
	b0 := fb.NewBlock()
	bDead := fb.NewBlock()
	bLive := fb.NewBlock()

	// Entry: live result slot + dead comma-ok type assert on unboxed float64.
	slot, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, intT, []goir.TypeID{p.AddPointerType(intT)})
	liveConst := b0.AddConstInt(intT, 7)
	taRes, m2 := b0.AddMemOp(goir.OpTypeAssert, m1.ID(), 0, 0, f64T, []goir.TypeID{f64T, boolT}, fb.Param(0))
	b0.Set(goir.If(taRes[1].ID(), bDead.BlockID(), bLive.BlockID()))

	// Pruned branch: defines a dead value and returns it.
	deadVal := bDead.AddConstInt(intT, 99)
	bDead.Set(goir.Ret(deadVal.ID()))

	// Surviving branch: stores liveConst and returns it (taRes[0] has NO live use!).
	_, _ = bLive.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, slot[0].ID(), liveConst.ID())
	bLive.Set(goir.Ret(liveConst.ID()))

	fb.SetResultSlots([]ssa.ValueID{slot[0].ID()})
	fb.SetVars([]goir.VarDebug{
		{Name: "liveVar", ValueID: liveConst.ID()},
		{Name: "prunedVar", ValueID: deadVal.ID()},
		{Name: "elidedAssertVar", ValueID: taRes[0].ID()},
	})
	p.AddFunc(fb)

	// Main entry that never boxes float64.
	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	mfb := p.NewFuncBuilder("example.com/remap.main", voidSig)
	mb0 := mfb.NewBlock()
	mb0.Set(goir.Ret())
	p.AddFunc(mfb)

	p.Freeze()
	sum := goir.ComputeSummary(p)
	facts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:         "example.com/remap",
		BuildConfigSalt: sha256.Sum256([]byte("remap-test")),
	})

	work := p.Derive()
	if err := Run(work, facts, Options{}); err != nil {
		t.Fatalf("devirtualize.Run: %v", err)
	}
	rebuilt := work.Func("example.com/remap.F")
	if got := rebuilt.ResultSlot(0); got == ssa.NoValue {
		t.Fatal("expected live result slot to remain mapped")
	}
	if rebuilt.NumVars() != 1 {
		t.Fatalf("expected only liveVar to remain, got %d vars", rebuilt.NumVars())
	}
	v0 := rebuilt.Var(0)
	if v0.Name != "liveVar" || v0.ValueID == ssa.NoValue || v0.ValueID == 0 {
		t.Fatalf("expected liveVar with valid remapped ValueID (not v0/NoValue), got %+v", v0)
	}

	// Direct negative test: an unmapped value in a LIVE block MUST panic loudly.
	origFn := p.Func("example.com/remap.F")
	inRPO := make([]bool, origFn.NumBlocks())
	inRPO[0] = true
	inRPO[int(bLive.BlockID())] = true
	// Pruned block value returns ssa.NoValue cleanly.
	if got := remapRebuiltValue(origFn, deadVal.ID(), nil, inRPO, nil, nil); got != ssa.NoValue {
		t.Fatalf("pruned block value remapped to %v, want NoValue", got)
	}
	// Missing mapping for a live-block value MUST panic.
	var panicMsg string
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicMsg, _ = r.(string)
			}
		}()
		_ = remapRebuiltValue(origFn, liveConst.ID(), nil, inRPO, nil, nil)
	}()
	if !strings.Contains(panicMsg, "missing value remap for live value") {
		t.Fatalf("expected panic on missing live-value remap, got %q", panicMsg)
	}
}

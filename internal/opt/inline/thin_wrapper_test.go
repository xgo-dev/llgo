package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestInlineThinWrapperNegativeGuards(t *testing.T) {
	p := goir.NewPackage("example.com/wguard", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrT := p.AddBasicType(goir.TypeUnsafePtr)
	sig2 := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64, boolT}, directive.CallConvGo, false)
	sig1 := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	addMedium := func(name string) goir.SymID {
		fb := p.NewFuncBuilder(name, sig2)
		b := fb.NewBlock()
		acc := fb.Param(0)
		c1 := b.AddConstInt(i64, 1)
		for range 120 {
			acc = b.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1.ID()).ID()
		}
		ok := b.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, acc, c1.ID())
		b.Set(goir.Ret(acc, ok.ID()))
		_ = p.AddFunc(fb)
		return p.AddSymbol(name)
	}

	// 1. Multi-block caller (not 1 live block).
	sMulti := addMedium("example.com/wguard.implMulti")
	fbMulti := p.NewFuncBuilder("example.com/wguard.MultiBlk", sig1)
	bm0, bm1, bm2 := fbMulti.NewBlock(), fbMulti.NewBlock(), fbMulti.NewBlock()
	c0 := bm0.AddConstInt(i64, 0)
	cond := bm0.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, fbMulti.Param(0), c0.ID())
	bm0.Set(goir.If(cond.ID(), bm1.BlockID(), bm2.BlockID()))
	rM, _ := bm1.AddCall(fbMulti.InitMem(), sMulti, []goir.TypeID{i64, boolT}, fbMulti.Param(0))
	bm1.Set(goir.Ret(rM[0].ID()))
	bm2.Set(goir.Ret(c0.ID()))
	_ = p.AddFunc(fbMulti)

	// 2. Post-call arithmetic (disallowed post-call op).
	sPost := addMedium("example.com/wguard.implPost")
	fbPost := p.NewFuncBuilder("example.com/wguard.PostOp", sig1)
	bp := fbPost.NewBlock()
	rP, _ := bp.AddCall(fbPost.InitMem(), sPost, []goir.TypeID{i64, boolT}, fbPost.Param(0))
	cp1 := bp.AddConstInt(i64, 1)
	sum := bp.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, rP[0].ID(), cp1.ID())
	bp.Set(goir.Ret(sum.ID()))
	_ = p.AddFunc(fbPost)

	// 3. No param forwarded (passes only constant to callee despite having param).
	sNoFwd := addMedium("example.com/wguard.implNoFwd")
	fbNoFwd := p.NewFuncBuilder("example.com/wguard.NoParamFwd", sig1)
	bnf := fbNoFwd.NewBlock()
	cnf := bnf.AddConstInt(i64, 7)
	rNF, _ := bnf.AddCall(fbNoFwd.InitMem(), sNoFwd, []goir.TypeID{i64, boolT}, cnf.ID())
	bnf.Set(goir.Ret(rNF[0].ID()))
	_ = p.AddFunc(fbNoFwd)

	// 4. Too many allowed non-plumbing ops (> thinWrapperMaxOps=10) before call.
	sMany := addMedium("example.com/wguard.implMany")
	sigPtr := p.AddFuncType([]goir.TypeID{ptrT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbMany := p.NewFuncBuilder("example.com/wguard.ManyLoads", sigPtr)
	bml := fbMany.NewBlock()
	mem := fbMany.InitMem()
	var last ssa.ValueID
	for range 12 {
		lv, mNext := bml.AddMemOp(goir.OpLoad, mem, 0, 0, 0, []goir.TypeID{i64}, fbMany.Param(0))
		last, mem = lv[0].ID(), mNext.ID()
	}
	rML, _ := bml.AddCall(mem, sMany, []goir.TypeID{i64, boolT}, last)
	bml.Set(goir.Ret(rML[0].ID()))
	_ = p.AddFunc(fbMany)

	// 5. Caller returning non-call pre-call load (fails return-value check).
	sRetLoad := addMedium("example.com/wguard.implRetLoad")
	fbRetLoad := p.NewFuncBuilder("example.com/wguard.RetLoad", sigPtr)
	brl := fbRetLoad.NewBlock()
	lv, mrl := brl.AddMemOp(goir.OpLoad, fbRetLoad.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbRetLoad.Param(0))
	_, _ = brl.AddCall(mrl.ID(), sRetLoad, []goir.TypeID{i64, boolT}, lv[0].ID())
	brl.Set(goir.Ret(lv[0].ID()))
	_ = p.AddFunc(fbRetLoad)

	// 6. Single-block caller with OpConvert forwarding param (positive multi-hop walk in callForwardsParam).
	sConv := addMedium("example.com/wguard.implConv")
	fbConv := p.NewFuncBuilder("example.com/wguard.ConvFwd", sig1)
	bc := fbConv.NewBlock()
	cv := bc.AddOp(goir.OpConvert, i64, 0, 0, 0, i64, fbConv.Param(0))
	rC, _ := bc.AddCall(fbConv.InitMem(), sConv, []goir.TypeID{i64, boolT}, cv.ID())
	bc.Set(goir.Ret(rC[0].ID()))
	_ = p.AddFunc(fbConv)

	p.Freeze()
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{p.Summary()}, [32]byte{2})
	work := p.Derive()
	if err := inline.Run(work, facts, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	for _, tc := range []struct {
		caller, callee string
		wantInlined    bool
	}{
		{"example.com/wguard.MultiBlk", "example.com/wguard.implMulti", false},
		{"example.com/wguard.PostOp", "example.com/wguard.implPost", false},
		{"example.com/wguard.NoParamFwd", "example.com/wguard.implNoFwd", false},
		{"example.com/wguard.ManyLoads", "example.com/wguard.implMany", false},
		{"example.com/wguard.RetLoad", "example.com/wguard.implRetLoad", false},
		{"example.com/wguard.ConvFwd", "example.com/wguard.implConv", true},
	} {
		stillCalls := strings.Contains(work.Func(tc.caller).String(), tc.callee)
		if stillCalls == tc.wantInlined {
			t.Fatalf("%s -> %s: stillCalls=%v, wantInlined=%v", tc.caller, tc.callee, stillCalls, tc.wantInlined)
		}
	}
}

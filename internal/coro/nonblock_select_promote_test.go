package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestNonBlockSelectAllocNotPromotedBeforeLaterSuspend(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	arrT := pkg.AddArrayType(uptr, 4)
	ptrArr := pkg.AddPointerType(arrT)

	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.LaterSuspend", voidSig)
	symSusp := pkg.AddSymbol("demo.LaterSuspend")

	fb := pkg.NewFuncBuilder("demo.PollThenMaybeSuspend", fnSig)
	b0 := fb.NewBlock()
	c1 := b0.AddConstInt(i64, 1)
	c4 := b0.AddConstInt(i64, 4)
	buf, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, arrT, []goir.TypeID{ptrArr})
	cas0 := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, buf[0].ID())
	_, m2 := b0.AddMemOp(goir.OpChanSelect, m1.ID(), 0, 0, 0, nil, cas0.ID(), c4.ID())
	fb.Value(m2.ID()).SetFlags(goir.FlagNonBlock)
	_, _ = b0.AddCall(m2.ID(), symSusp, nil)
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fb.Param(0), c1.ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.LaterSuspend", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.PollThenMaybeSuspend", DirectCalls: []string{"demo.LaterSuspend"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if !out.Func("demo.PollThenMaybeSuspend$resume").Valid() {
		t.Fatal("expected PollThenMaybeSuspend$resume")
	}
	if got := len(layouts["demo.PollThenMaybeSuspend"].PromotedAllocs()); got != 0 {
		t.Fatalf("non-blocking select stack alloc should not be promoted before later suspend, got %d promoted allocs", got)
	}
}

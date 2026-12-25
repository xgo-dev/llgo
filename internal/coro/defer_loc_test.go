package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestDeferRunLocPropagation verifies that Stage 5 coroutine defer draining
// preserves OpDeferRun's source location and inline-site index on both direct
// and indirect deferred calls (including returned values and memory tokens).
func TestDeferRunLocPropagation(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	fIdx := pkg.InternSrcFile("demo.go")
	runLoc := goir.SrcLoc{FileIdx: fIdx, Line: 77, Col: 1}

	retFnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.CleanupRet", retFnSig)
	symCleanup := pkg.AddSymbol("demo.CleanupRet")

	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64, retFnSig}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.DeferLoc", fnSig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch, tag, cb := fb.Param(0), fb.Param(1), fb.Param(2)

	// Push both a direct deferred call with a result and an indirect deferred call.
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symCleanup, 0, nil, tag)
	_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, 0, 0, nil, cb, tag)
	recvRes, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	_, m4 := b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	m4.SetLoc(runLoc)
	m4.SetInlSite(1)
	b0.Set(goir.Ret(recvRes[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.CleanupRet"},
		goir.FuncSummary{Sym: "demo.DeferLoc", LocalSuspend: true, DirectCalls: []string{"demo.CleanupRet"}},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: make(map[string]*coro.FrameLayout)})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	fRes := out.Func("demo.DeferLoc$resume")
	if !fRes.Valid() {
		t.Fatal("missing demo.DeferLoc$resume")
	}
	var sawDirect, sawIndirect bool
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			v := fRes.Value(b.ValueID(pos))
			if v.Loc() != runLoc || v.InlSite() != 1 {
				continue
			}
			switch v.Op() {
			case goir.OpCall:
				sawDirect = true
			case goir.OpCallIndirect:
				sawIndirect = true
			}
		}
	}
	if !sawDirect || !sawIndirect {
		t.Fatalf("expected OpDeferRun loc propagated to direct=%v indirect=%v calls in:\n%s",
			sawDirect, sawIndirect, fRes.String())
	}
}

package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestLowerChanRecvElidesRedundantMemset verifies that pointer-bearing channel
// receives whose stack slot is registered in ShadowFrame.Ranges emit ONLY the
// dominating gcshadow slot-zeroing OpMemset (never a second redundant OpMemset
// right before runtime.chanrecvGo), and emit zero OpMemset under ProfileNoGC.
func TestLowerChanRecvElidesRedundantMemset(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	buildPkg := func() *goir.Package {
		pkg := goir.NewPackage("example.com/chanzero", 8, 8)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		ptrI64 := pkg.AddPointerType(i64T)
		strT := pkg.AddBasicType(goir.TypeString)
		chPtr := pkg.AddChanType(ptrI64, 3)
		chStr := pkg.AddChanType(strT, 3)

		// Loop receiving *int64 from a channel.
		sigLoop := pkg.AddFuncType([]goir.TypeID{chPtr, i64T}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
		fbLoop := pkg.NewFuncBuilder("example.com/chanzero.RecvLoop", sigLoop)
		b0 := fbLoop.AddBlock()
		bHead := fbLoop.AddBlock()
		bExit := fbLoop.AddBlock()
		zero := fbLoop.AddConstInt(b0, i64T, 0)
		one := fbLoop.AddConstInt(b0, i64T, 1)
		nilPtr := fbLoop.AddConstNil(b0, ptrI64)
		fbLoop.SetBlock(b0, goir.Plain(bHead))

		mPhi := fbLoop.AddPhi(bHead, pkg.MemType(), fbLoop.InitMem())
		iPhi := fbLoop.AddPhi(bHead, i64T, zero)
		vPhi := fbLoop.AddPhi(bHead, ptrI64, nilPtr)
		recvRes, mRecv := fbLoop.Block(bHead).AddMemOp(goir.OpChanRecv, mPhi, 0, 0, 0, []goir.TypeID{ptrI64, boolT}, fbLoop.Param(0))
		nextI := fbLoop.Block(bHead).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, one)
		more := fbLoop.Block(bHead).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, nextI.ID(), fbLoop.Param(1))
		fbLoop.SetBlock(bHead, goir.If(more.ID(), bHead, bExit).WithEdgePhis(0,
			goir.PhiIncoming{Phi: mPhi, Value: mRecv.ID()},
			goir.PhiIncoming{Phi: iPhi, Value: nextI.ID()},
			goir.PhiIncoming{Phi: vPhi, Value: recvRes[0].ID()},
		))
		fbLoop.SetBlock(bExit, goir.Ret(recvRes[0].ID()))
		pkg.AddFunc(fbLoop)

		// Single string receive.
		sigStr := pkg.AddFuncType([]goir.TypeID{chStr}, []goir.TypeID{strT}, directive.CallConvGo, false)
		fbStr := pkg.NewFuncBuilder("example.com/chanzero.RecvStr", sigStr)
		sb0 := fbStr.NewBlock()
		sRes, _ := sb0.AddMemOp(goir.OpChanRecv, fbStr.InitMem(), 0, 0, 0, []goir.TypeID{strT}, fbStr.Param(0))
		sb0.Set(goir.Ret(sRes[0].ID()))
		pkg.AddFunc(fbStr)

		pkg.Freeze()
		return pkg
	}

	cguPrecise, err := lower.Run(buildPkg(), nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(precise): %v", err)
	}
	for _, sym := range []string{"example.com/chanzero.RecvLoop", "example.com/chanzero.RecvStr"} {
		fn := cguPrecise.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if got := countOp(fn, lir.OpMemset); got != 1 {
			t.Fatalf("%s precise OpMemset count = %d, want 1 (only dominating gcshadow zeroing)", sym, got)
		}
		// Ensure the OpMemset is in b0, NOT in the block calling runtime.chanrecvGo inside the loop.
		if sym == "example.com/chanzero.RecvLoop" {
			for bi := range fn.NumBlocks() {
				b := fn.Block(ssa.BlockID(bi))
				hasRecv, hasMemset := false, false
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && v.AuxSym == "runtime.chanrecvGo" {
						hasRecv = true
					}
					if v.Op == lir.OpMemset {
						hasMemset = true
					}
				}
				if hasRecv && hasMemset && bi != 0 {
					t.Fatalf("%s block b%d still emits redundant OpMemset alongside runtime.chanrecvGo", sym, bi)
				}
			}
		}
	}

	cguNoGC, err := lower.Run(buildPkg(), nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfileNoGC.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(nogc): %v", err)
	}
	for _, sym := range []string{"example.com/chanzero.RecvLoop", "example.com/chanzero.RecvStr"} {
		fn := cguNoGC.Func(sym)
		if got := countOp(fn, lir.OpMemset); got != 0 {
			t.Fatalf("%s nogc OpMemset count = %d, want 0", sym, got)
		}
	}
}

// TestLowerMultiPtrHeapStoreSingleGCGuard verifies that multi-pointer small
// struct stores and large pointer-bearing aggregate heap stores fold both
// pre-Yuasa and post-Dijkstra range write barriers under a single runtime.gcPhase
// guard tagged with lir.FlagUnlikely, leaving the fast path call-free.
func TestLowerMultiPtrHeapStoreSingleGCGuard(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	pkg := goir.NewPackage("example.com/wbguard", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	pairT := pkg.AddStructType("example.com/wbguard.Pair", []goir.FieldDesc{
		{Name: "A", TypeID: ptrI64},
		{Name: "B", TypeID: ptrI64},
	})
	largeT := pkg.AddArrayType(ptrI64, 12) // 96 bytes (> 64B large aggregate)

	fbSmall := pkg.NewFuncBuilder("example.com/wbguard.StorePair",
		pkg.AddFuncType([]goir.TypeID{pkg.AddPointerType(pairT), pairT}, nil, directive.CallConvGo, false))
	sb := fbSmall.NewBlock()
	_, _ = sb.AddMemOp(goir.OpStore, fbSmall.InitMem(), 0, 0, 0, nil, fbSmall.Param(0), fbSmall.Param(1))
	sb.Set(goir.Ret())
	pkg.AddFunc(fbSmall)

	fbLarge := pkg.NewFuncBuilder("example.com/wbguard.StoreLarge",
		pkg.AddFuncType([]goir.TypeID{pkg.AddPointerType(largeT), largeT}, nil, directive.CallConvGo, false))
	lb := fbLarge.NewBlock()
	_, _ = lb.AddMemOp(goir.OpStore, fbLarge.InitMem(), 0, 0, 0, nil, fbLarge.Param(0), fbLarge.Param(1))
	lb.Set(goir.Ret())
	pkg.AddFunc(fbLarge)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	for _, tc := range []struct {
		sym     string
		writeOp lir.Op
	}{
		{"example.com/wbguard.StorePair", lir.OpStore},
		{"example.com/wbguard.StoreLarge", lir.OpMemmove},
	} {
		fn := cgu.Func(tc.sym)
		if fn == nil {
			t.Fatalf("missing %s", tc.sym)
		}
		gcGuardLoads := 0
		unlikelyChecks := 0
		fastWriteBlocks := 0
		slowWBBlocks := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			hasWrite := false
			wbCalls := 0
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpLoad && v.NumArgs() == 1 {
					src := fn.Value(v.ArgID(0))
					if src.Op == lir.OpSymAddr && src.AuxSym == "runtime.gcPhase" {
						gcGuardLoads++
					}
				}
				if (v.Op == lir.OpICmp || v.Op == lir.OpTrunc) && v.HasFlag(lir.FlagUnlikely) {
					unlikelyChecks++
				}
				if v.Op == tc.writeOp {
					hasWrite = true
				}
				if v.Op == lir.OpCall && v.AuxSym == "runtime.gcWriteBarrierRange" {
					wbCalls++
				}
			}
			if hasWrite && wbCalls == 0 {
				fastWriteBlocks++
			}
			if hasWrite && wbCalls == 2 {
				slowWBBlocks++
			}
		}
		if gcGuardLoads != 1 {
			t.Fatalf("%s: runtime.gcPhase load count = %d, want 1", tc.sym, gcGuardLoads)
		}
		if unlikelyChecks != 1 {
			t.Fatalf("%s: FlagUnlikely branch check count = %d, want 1", tc.sym, unlikelyChecks)
		}
		if fastWriteBlocks != 1 || slowWBBlocks != 1 {
			t.Fatalf("%s: fastWriteBlocks=%d slowWBBlocks=%d, want 1 and 1", tc.sym, fastWriteBlocks, slowWBBlocks)
		}
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `call i1 @"llvm.expect.i1"(i1 `) || !strings.Contains(ir, `, i1 false)`) {
		t.Fatalf("expected llvm.expect.i1(..., false) for folded write-barrier guard in IR:\n%s", ir)
	}
}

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

func TestOvertakeP1_FuncAttrsNoMinSizeOnHotStdlibAndResume(t *testing.T) {
	pkg := goir.NewPackage("text/template", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	strT := pkg.AddBasicType(goir.TypeString)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	i32T := pkg.AddBasicType(goir.TypeInt32)

	helperSig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	pkg.NewFunc("text/template.step", helperSig)
	symStep := pkg.AddSymbol("text/template.step")

	// 1. Hot stdlib function with loop and multiple calls: must NOT receive AttrMinSize/AttrOptSize/AttrCold.
	fbHot := pkg.NewFuncBuilder("(*text/template.state).walk", helperSig)
	hb0 := fbHot.NewBlock()
	hbLoop := fbHot.NewBlock()
	hbExit := fbHot.NewBlock()
	m := fbHot.InitMem()
	x := fbHot.Param(0)
	hb0.Set(goir.Plain(hbLoop.BlockID()))
	mPhi := hbLoop.AddPhi(pkg.MemType(), m)
	r1, m1 := hbLoop.AddCall(mPhi.ID(), symStep, []goir.TypeID{i64T}, x)
	r2, m2 := hbLoop.AddCall(m1.ID(), symStep, []goir.TypeID{i64T}, r1[0].ID())
	c0 := hbLoop.AddConstInt(i64T, 0)
	cond := hbLoop.AddOp(goir.OpCmpGT, pkg.AddBasicType(goir.TypeBool), ssa.NoValue, 0, 0, 0, r2[0].ID(), c0.ID())
	hbLoop.Set(goir.If(cond.ID(), hbLoop.BlockID(), hbExit.BlockID()).WithEdgePhis(0, goir.PhiIncoming{Phi: mPhi.ID(), Value: m2.ID()}))
	hbExit.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fbHot)

	// 2. Cold Error() method: MUST retain AttrCold | AttrOptSize | AttrMinSize.
	errSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	fbErr := pkg.NewFuncBuilder("(text/template.ExecError).Error", errSig)
	eb := fbErr.NewBlock()
	zStr := eb.AddOp(goir.OpConstZero, strT, ssa.NoValue, 0, 0, 0)
	eb.Set(goir.Ret(zStr.ID()))
	pkg.AddFunc(fbErr)

	// 3. Cold init and $deferUnwind: MUST retain AttrCold | AttrOptSize | AttrMinSize | AttrNoInline.
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fbInit := pkg.NewFuncBuilder("text/template.init", voidSig)
	fbInit.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbInit)

	fbDeferUnw := pkg.NewFuncBuilder("text/template.foo$deferUnwind", voidSig)
	fbDeferUnw.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbDeferUnw)

	// 4. Acyclic / multi-site stdlib $resume: AttrCold | AttrOptSize | AttrNoInline, NEVER AttrMinSize.
	resSig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fbResBig := pkg.NewFuncBuilder("text/template.big$resume", resSig)
	prev := fbResBig.NewBlock()
	for range 10 {
		next := fbResBig.NewBlock()
		prev.Set(goir.Plain(next.BlockID()))
		prev = next
	}
	z32 := prev.AddConstInt(i32T, 0)
	prev.Set(goir.Ret(z32.ID()))
	pkg.AddFunc(fbResBig)
	pkg.SetCoroFrameMeta("text/template.big", goir.CoroFrameMeta{
		Size:           64,
		NumSites:       4,
		HasLoopSuspend: false,
	})

	// 5. NoInline $resume without CoroFrameMeta: AttrCold | AttrOptSize | AttrNoInline, NEVER AttrMinSize.
	fbResNI := pkg.NewFuncBuilder("text/template.ni$resume", resSig)
	fbResNI.SetPolicy(goir.PolicyNoInline)
	nb := fbResNI.NewBlock()
	nz := nb.AddConstInt(i32T, 0)
	nb.Set(goir.Ret(nz.ID()))
	pkg.AddFunc(fbResNI)

	// 6. Hot loop-suspending $resume (<10 blocks, <3 sites): ZERO cold/size/noinline attrs.
	fbResLoop := pkg.NewFuncBuilder("text/template.hotloop$resume", resSig)
	lb := fbResLoop.NewBlock()
	lz := lb.AddConstInt(i32T, 0)
	lb.Set(goir.Ret(lz.ID()))
	pkg.AddFunc(fbResLoop)
	pkg.SetCoroFrameMeta("text/template.hotloop", goir.CoroFrameMeta{
		Size:           32,
		NumSites:       1,
		HasLoopSuspend: true,
	})

	pkg.Freeze()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	hotFn := cgu.Func("(*text/template.state).walk")
	if hotFn.Spec.Attr&(lir.AttrMinSize|lir.AttrOptSize|lir.AttrCold) != 0 {
		t.Fatalf("hot stdlib walk got unexpected size/cold attrs: %v", hotFn.Spec.Attr)
	}

	errFn := cgu.Func("(text/template.ExecError).Error")
	wantColdSize := lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize
	if errFn.Spec.Attr&wantColdSize != wantColdSize {
		t.Fatalf("Error() attr = %v, want %v", errFn.Spec.Attr, wantColdSize)
	}

	for _, sym := range []string{"text/template.init", "text/template.foo$deferUnwind"} {
		fn := cgu.Func(sym)
		want := wantColdSize | lir.AttrNoInline
		if fn.Spec.Attr&want != want {
			t.Fatalf("%s attr = %v, want %v", sym, fn.Spec.Attr, want)
		}
	}

	wantAcyclicRes := lir.AttrCold | lir.AttrOptSize | lir.AttrNoInline
	for _, sym := range []string{"text/template.big$resume", "text/template.ni$resume"} {
		fn := cgu.Func(sym)
		if fn.Spec.Attr&wantAcyclicRes != wantAcyclicRes {
			t.Fatalf("%s attr = %v, want %v", sym, fn.Spec.Attr, wantAcyclicRes)
		}
		if fn.Spec.Attr&lir.AttrMinSize != 0 {
			t.Fatalf("%s must not carry AttrMinSize: %v", sym, fn.Spec.Attr)
		}
	}

	loopResFn := cgu.Func("text/template.hotloop$resume")
	if loopResFn.Spec.Attr&(lir.AttrMinSize|lir.AttrOptSize|lir.AttrCold|lir.AttrNoInline) != 0 {
		t.Fatalf("hotloop$resume got unexpected cold/size/noinline attrs: %v", loopResFn.Spec.Attr)
	}
}

func TestOvertakeP1_WriteBarrierDropsDeadTLSArgAndElidesLeafTLS(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/wbnotls", spec.WordSize(), spec.PtrSize())
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	ptrPtrI64 := pkg.AddPointerType(ptrI64)
	sliceT := pkg.AddSliceType(ptrI64)
	twoPtrStruct := pkg.AddStructType("example.com/wbnotls.Pair", []goir.FieldDesc{
		{Name: "A", TypeID: ptrI64},
		{Name: "B", TypeID: ptrI64},
	})
	ptrPair := pkg.AddPointerType(twoPtrStruct)
	bigStruct := pkg.AddStructType("example.com/wbnotls.Big", []goir.FieldDesc{
		{Name: "P", TypeID: ptrI64},
		{Name: "Pad", TypeID: pkg.AddArrayType(i64T, 10)},
	})
	ptrBig := pkg.AddPointerType(bigStruct)

	// Leaf pointer-storing function: must emit 2-arg gcWriteBarrier / gcWriteBarrierRange
	// and ZERO runtime.tlsPtr() calls!
	sig := pkg.AddFuncType(
		[]goir.TypeID{ptrPtrI64, ptrI64, ptrPair, twoPtrStruct, ptrBig, ptrBig, sliceT, sliceT},
		nil, directive.CallConvGo, false,
	)
	fb := pkg.NewFuncBuilder("example.com/wbnotls.StoreAndCopy", sig)
	b0 := fb.NewBlock()
	m := fb.InitMem()
	_, m1 := b0.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, fb.Param(0), fb.Param(1))
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, fb.Param(2), fb.Param(3))
	ldBig, m3 := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{bigStruct}, fb.Param(5))
	_, m4 := b0.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, fb.Param(4), ldBig[0].ID())
	_, m5 := b0.AddMemOp(goir.OpSliceCopy, m4.ID(), 0, 0, 0, []goir.TypeID{i64T}, fb.Param(6), fb.Param(7))
	_, _ = b0.AddMemOp(goir.OpMemZero, m5.ID(), 0, 0, 0, nil, fb.Param(6))
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/wbnotls.StoreAndCopy")
	if fn == nil {
		t.Fatal("missing StoreAndCopy")
	}
	if got := countCallSym(fn, "runtime.tlsPtr"); got != 0 {
		t.Fatalf("leaf WB-only function emitted %d runtime.tlsPtr calls, want 0", got)
	}
	wbCount, wbrCount := 0, 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op != lir.OpCall {
				continue
			}
			switch v.AuxSym {
			case "__llgo.inline.gcWriteBarrier":
				wbCount++
				if v.NumArgs() != 2 {
					t.Fatalf("gcWriteBarrier arity = %d, want 2 (dst, val)", v.NumArgs())
				}
			case "__llgo.inline.gcWriteBarrierRange":
				wbrCount++
				if v.NumArgs() != 2 {
					t.Fatalf("gcWriteBarrierRange arity = %d, want 2 (dst, sz)", v.NumArgs())
				}
			}
		}
	}
	if wbCount != 1 || wbrCount != 7 {
		t.Fatalf("inlined WB counts = (wb=%d, wbr=%d), want (1, 7)", wbCount, wbrCount)
	}
}

func TestOvertakeP1_InlineItabTypeAndStraightFallthroughTypeAssert(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"wasip1", "wasm"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("example.com/ifaceopt", spec.WordSize(), spec.PtrSize())
			i64T := pkg.AddBasicType(goir.TypeInt64)
			boolT := pkg.AddBasicType(goir.TypeBool)
			emptyStructT := pkg.AddStructType("example.com/ifaceopt.Empty", nil)
			anyT := pkg.AddInterfaceType("any", nil)
			mSig := pkg.AddFuncType(nil, []goir.TypeID{i64T}, directive.CallConvGo, false)
			nonEmptyIfaceT := pkg.AddInterfaceType("example.com/ifaceopt.Getter", []goir.MethodDesc{
				{Name: "Get", SigID: mSig},
			})

			// 1. Non-empty interface -> any (MakeIface) + IfaceType + TypeAssert(->any) + TypeAssert(eface->Empty) + TypeAssert(nonEmpty->Empty).
			sig := pkg.AddFuncType(
				[]goir.TypeID{nonEmptyIfaceT, anyT},
				[]goir.TypeID{boolT}, directive.CallConvGo, false,
			)
			fb := pkg.NewFuncBuilder("example.com/ifaceopt.Check", sig)
			b0 := fb.NewBlock()
			m := fb.InitMem()
			ne := fb.Param(0)
			ef := fb.Param(1)

			// Non-empty -> any conversion (must inline itab.typ instead of runtime.itabType).
			asAny := b0.AddOp(goir.OpMakeIface, anyT, ssa.NoValue, 0, 0, nonEmptyIfaceT, ne)
			// OpIfaceType on non-empty interface (must inline itab.typ).
			_ = b0.AddOp(goir.OpIfaceType, pkg.AddBasicType(goir.TypeUnsafePtr), ssa.NoValue, 0, 0, 0, ne)
			// TypeAssert non-empty -> any comma-ok (must inline itab.typ).
			taAny, m1 := b0.AddMemOp(goir.OpTypeAssert, m, 0, 0, anyT, []goir.TypeID{anyT, boolT}, ne)
			// Concrete eface -> struct{} comma-ok (must use llvm.expect.i1 straight fall-through).
			taEf, m2 := b0.AddMemOp(goir.OpTypeAssert, m1.ID(), 0, 0, emptyStructT, []goir.TypeID{emptyStructT, boolT}, ef)
			// Concrete non-empty -> struct{} comma-ok (must use llvm.expect.i1 straight fall-through).
			taNe, _ := b0.AddMemOp(goir.OpTypeAssert, m2.ID(), 0, 0, emptyStructT, []goir.TypeID{emptyStructT, boolT}, ne)
			_ = asAny
			and1 := b0.AddOp(goir.OpAnd, boolT, ssa.NoValue, 0, 0, 0, taAny[1].ID(), taEf[1].ID())
			and2 := b0.AddOp(goir.OpAnd, boolT, ssa.NoValue, 0, 0, 0, and1.ID(), taNe[1].ID())
			b0.Set(goir.Ret(and2.ID()))
			pkg.AddFunc(fb)
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			fn := cgu.Func("example.com/ifaceopt.Check")
			if fn == nil {
				t.Fatal("missing Check")
			}
			if got := countCallSym(fn, "runtime.itabType"); got != 0 {
				t.Fatalf("expected 0 out-of-line runtime.itabType calls, got %d", got)
			}
			expectCount := 0
			itabLoadCount := 0
			for bi := range fn.NumBlocks() {
				b := fn.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					if v.Op == lir.OpLLVMIntrinsic && v.AuxSym == "llvm.expect.i1" {
						expectCount++
					}
					if v.Op == lir.OpFieldPtr && v.AuxSym == "itab.typ" && v.AuxInt == spec.WordSize() {
						itabLoadCount++
					}
				}
			}
			if expectCount != 2 {
				t.Fatalf("expected 2 llvm.expect.i1 fast-hit hints (eface + non-empty concrete assert), got %d", expectCount)
			}
			if itabLoadCount < 4 {
				t.Fatalf("expected >= 4 inline itab.typ field loads, got %d", itabLoadCount)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}
			if !strings.Contains(ir, `call i1 @"llvm.expect.i1"`) {
				t.Fatalf("missing llvm.expect.i1 in emitted IR:\n%s", ir)
			}
		})
	}
}

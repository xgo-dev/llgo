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

func TestLowerSinglePtrLeafAndCoroFrameNoWriteBarriers(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "386"},
		{"wasip1", "wasm"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("example.com/wbopt", spec.WordSize(), spec.PtrSize())
			i64T := pkg.AddBasicType(goir.TypeInt64)
			i32T := pkg.AddBasicType(goir.TypeInt32)
			uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
			strT := pkg.AddBasicType(goir.TypeString)
			ptrI64 := pkg.AddPointerType(i64T)
			sliceT := pkg.AddSliceType(ptrI64)
			anyT := pkg.AddInterfaceType("", nil)
			onePtrStruct := pkg.AddStructType("example.com/wbopt.TimeLike", []goir.FieldDesc{
				{Name: "Wall", TypeID: i64T},
				{Name: "Loc", TypeID: ptrI64},
			})
			ptrStr := pkg.AddPointerType(strT)
			ptrSlice := pkg.AddPointerType(sliceT)
			ptrAny := pkg.AddPointerType(anyT)
			ptrOne := pkg.AddPointerType(onePtrStruct)

			// 1. Heap stores of string, slice, interface, and 1-pointer struct emit
			// 1 runtime.gcWriteBarrier each (4 total) and 0 gcWriteBarrierRange.
			sigHeap := pkg.AddFuncType(
				[]goir.TypeID{ptrStr, strT, ptrSlice, sliceT, ptrAny, anyT, ptrOne, onePtrStruct},
				nil, directive.CallConvGo, false,
			)
			fbH := pkg.NewFuncBuilder("example.com/wbopt.HeapStores", sigHeap)
			hb := fbH.NewBlock()
			hm := fbH.InitMem()
			_, m1 := hb.AddMemOp(goir.OpStore, hm, 0, 0, 0, nil, fbH.Param(0), fbH.Param(1))
			_, m2 := hb.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, fbH.Param(2), fbH.Param(3))
			_, m3 := hb.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, fbH.Param(4), fbH.Param(5))
			_, _ = hb.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, fbH.Param(6), fbH.Param(7))
			hb.Set(goir.Ret())
			pkg.AddFunc(fbH)

			// 2. Coroutine frame allocation + $resume(tls, frame, retOut) spills emit 0 WBs.
			frameT := pkg.AddStructType("example.com/wbopt.CoroFrame", []goir.FieldDesc{
				{Name: "Child", TypeID: uptrT},
				{Name: "S", TypeID: strT},
				{Name: "One", TypeID: onePtrStruct},
			})
			ptrFrame := pkg.AddPointerType(frameT)
			sigParent := pkg.AddFuncType([]goir.TypeID{strT, onePtrStruct}, nil, directive.CallConvGo, false)
			fbP := pkg.NewFuncBuilder("example.com/wbopt.CoroParent", sigParent)
			pb := fbP.NewBlock()
			pm := fbP.InitMem()
			cf, pm1 := pb.AddMemOp(goir.OpCoroAllocFrame, pm, 64, 0, 0, []goir.TypeID{ptrFrame})
			fS := pb.AddOp(goir.OpFieldAddr, ptrStr, 0, 1, 0, 0, cf[0].ID())
			fOne := pb.AddOp(goir.OpFieldAddr, ptrOne, 0, 2, 0, 0, cf[0].ID())
			_, pm2 := pb.AddMemOp(goir.OpStore, pm1.ID(), 0, 0, 0, nil, fS.ID(), fbP.Param(0))
			_, _ = pb.AddMemOp(goir.OpStore, pm2.ID(), 0, 0, 0, nil, fOne.ID(), fbP.Param(1))
			pb.Set(goir.Ret())
			pkg.AddFunc(fbP)

			sigRes := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
			fbR := pkg.NewFuncBuilder("example.com/wbopt.CoroParent$resume", sigRes)
			rb := fbR.NewBlock()
			rm := fbR.InitMem()
			fPtr := rb.AddOp(goir.OpConvert, ptrFrame, 0, 0, 0, ptrFrame, fbR.Param(1))
			rfS := rb.AddOp(goir.OpFieldAddr, ptrStr, 0, 1, 0, 0, fPtr.ID())
			zeroStr := rb.AddOp(goir.OpConstZero, strT, 0, 0, 0, 0)
			_, rm1 := rb.AddMemOp(goir.OpStore, rm, 0, 0, 0, nil, rfS.ID(), zeroStr.ID())
			retPtr := rb.AddOp(goir.OpConvert, ptrStr, 0, 0, 0, ptrStr, fbR.Param(2))
			_, _ = rb.AddMemOp(goir.OpStore, rm1.ID(), 0, 0, 0, nil, retPtr.ID(), zeroStr.ID())
			c0 := rb.AddOp(goir.OpConstInt, i32T, 0, 0, 0, 0)
			rb.Set(goir.Ret(c0.ID()))
			pkg.AddFunc(fbR)

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}

			fnH := cgu.Func("example.com/wbopt.HeapStores")
			if got := countCallSym(fnH, "runtime.gcWriteBarrier"); got != 4 {
				t.Fatalf("HeapStores expected 4 runtime.gcWriteBarrier, got %d", got)
			}
			if got := countCallSym(fnH, "runtime.gcWriteBarrierRange"); got != 0 {
				t.Fatalf("HeapStores expected 0 runtime.gcWriteBarrierRange, got %d", got)
			}
			for _, sym := range []string{"example.com/wbopt.CoroParent", "example.com/wbopt.CoroParent$resume"} {
				fn := cgu.Func(sym)
				if got := countCallSym(fn, "runtime.gcWriteBarrier") + countCallSym(fn, "runtime.gcWriteBarrierRange"); got != 0 {
					t.Fatalf("%s expected 0 write barriers on cframe/retOut stores, got %d", sym, got)
				}
			}
		})
	}
}

func TestAttachRuntimeInlineHooksSkipsColdAndInitWB(t *testing.T) {
	cgu := lir.NewCGU("example.com/hookcold", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	sig := lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}}}

	addWB := func(sym string, attr lir.FuncAttr) {
		fn := cgu.AddFunc(lir.FuncSpec{Sym: sym, Linkage: lir.LinkExternal, Attr: attr, Sig: sig})
		b0 := fn.AddBlock()
		p0 := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
		p1 := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
		p2 := fn.AddValue(b0, lir.OpParam, ptrT, 2, "val")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", p0, p1, p2)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
	}
	addWB("example.com/hookcold.init", 0)
	addWB("example.com/hookcold.ColdResume$resume", lir.AttrCold)
	addWB("example.com/hookcold.Hot", 0)

	if err := lower.AttachRuntimeInlineHooks(cgu, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}
	if got := countCallSym(cgu.Func("example.com/hookcold.init"), "__llgo.inline.gcWriteBarrier"); got != 0 {
		t.Fatalf("init function must not inline WB hook, got %d", got)
	}
	if got := countCallSym(cgu.Func("example.com/hookcold.ColdResume$resume"), "__llgo.inline.gcWriteBarrier"); got != 0 {
		t.Fatalf("AttrCold function must not inline WB hook, got %d", got)
	}
	if got := countCallSym(cgu.Func("example.com/hookcold.Hot"), "__llgo.inline.gcWriteBarrier"); got != 1 {
		t.Fatalf("hot function expected 1 inlined WB hook, got %d", got)
	}
}

func TestLowerMathAndBitsHardwareIntrinsics(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		wantRoundFP  bool
		wantARM64FP  bool
	}{
		{"darwin", "arm64", true, true},
		{"linux", "amd64", false, false},
		{"linux", "386", false, false},
		{"wasip1", "wasm", true, false},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("example.com/intr", spec.WordSize(), spec.PtrSize())
			f64T := pkg.AddBasicType(goir.TypeFloat64)
			u64T := pkg.AddBasicType(goir.TypeUint64)
			u32T := pkg.AddBasicType(goir.TypeUint32)
			intT := pkg.AddBasicType(goir.TypeInt)

			sig := pkg.AddFuncType([]goir.TypeID{f64T, u64T, u32T, intT}, []goir.TypeID{f64T}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("example.com/intr.All", sig)
			b := fb.NewBlock()
			m := fb.InitMem()
			x, u64, u32, k := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)

			call1 := func(sym string, resT goir.TypeID, arg ssa.ValueID) ssa.ValueID {
				sid := pkg.AddSymbol(sym)
				res, nm := b.AddCall(m, sid, []goir.TypeID{resT}, arg)
				m = nm.ID()
				return res[0].ID()
			}
			r1 := call1("math.Sqrt", f64T, x)
			r2 := call1("math.Abs", f64T, r1)
			r3 := call1("math.Floor", f64T, r2)
			r4 := call1("math.Round", f64T, r3)
			bits64 := call1("math.Float64bits", u64T, r4)
			_ = call1("math.Float64frombits", f64T, bits64)
			_ = call1("math/bits.TrailingZeros32", intT, u32)
			_ = call1("math/bits.LeadingZeros64", intT, u64)
			_ = call1("math/bits.OnesCount32", intT, u32)
			_ = call1("math/bits.ReverseBytes64", u64T, u64)
			_ = call1("math/bits.Reverse32", u32T, u32)
			rotSym := pkg.AddSymbol("math/bits.RotateLeft32")
			_, mRot := b.AddCall(m, rotSym, []goir.TypeID{u32T}, u32, k)
			fmaSym := pkg.AddSymbol("math.FMA")
			fmaRes, _ := b.AddCall(mRot.ID(), fmaSym, []goir.TypeID{f64T}, r4, x, r1)
			b.Set(goir.Ret(fmaRes[0].ID()))
			pkg.AddFunc(fb)
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			for _, want := range []string{
				`@"llvm.sqrt.f64"`,
				`@"llvm.fabs.f64"`,
				`bitcast double`,
				`bitcast i64`,
				`@"llvm.cttz.i32"`,
				`@"llvm.ctlz.i64"`,
				`@"llvm.ctpop.i32"`,
				`@"llvm.bswap.i64"`,
				`@"llvm.bitreverse.i32"`,
				`@"llvm.fshl.i32"`,
			} {
				if !strings.Contains(ir, want) {
					t.Errorf("missing %s in emitted LLVM IR:\n%s", want, ir)
				}
			}
			if got := strings.Contains(ir, `@"llvm.floor.f64"`); got != tc.wantRoundFP {
				t.Errorf("llvm.floor.f64 present=%v, want %v", got, tc.wantRoundFP)
			}
			if got := strings.Contains(ir, `@"llvm.fma.f64"`); got != tc.wantARM64FP {
				t.Errorf("llvm.fma.f64 present=%v, want %v", got, tc.wantARM64FP)
			}
		})
	}
}

func TestLowerFastMapLookupNeedsNoShadowFrame(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package mapleaf

func LookupOnly(ms map[string]int, mi map[int]int, k string, id int) int {
	return ms[k] + mi[id]
}
`
	pkg := buildMapPkg(t, spec, "example.com/mapleaf", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/mapleaf.LookupOnly")
	if fn == nil {
		t.Fatal("missing LookupOnly")
	}
	if got := countCallPrefix(fn, "runtime.gcPush"); got != 0 {
		t.Fatalf("read-only fast map lookup should emit 0 runtime.gcPush*, got %d", got)
	}
	if got := countCallSym(fn, "runtime.mapaccess1_faststr"); got != 1 {
		t.Fatalf("expected 1 mapaccess1_faststr, got %d", got)
	}
	if got := countCallSym(fn, "runtime.mapaccess1_fast64"); got != 1 {
		t.Fatalf("expected 1 mapaccess1_fast64, got %d", got)
	}
}

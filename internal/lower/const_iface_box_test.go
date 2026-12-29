package lower_test

import (
	"math"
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

func TestLowerConstInterfaceBoxingElision(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch, preset string
	}{
		{"darwin", "arm64", ""},
		{"linux", "amd64", ""},
		{"linux", "386", ""},
		{"wasip1", "wasm", ""},
		{"", "", "riscv32-none"},
	} {
		name := tc.goos + "_" + tc.goarch
		if tc.preset != "" {
			name = tc.preset
		}
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := goir.NewPackage("example.com/cbox", spec.WordSize(), spec.PtrSize())
			i64 := pkg.AddBasicType(goir.TypeInt64)
			boolT := pkg.AddBasicType(goir.TypeBool)
			f32 := pkg.AddBasicType(goir.TypeFloat32)
			f64 := pkg.AddBasicType(goir.TypeFloat64)
			strT := pkg.AddBasicType(goir.TypeString)
			arr4 := pkg.AddArrayType(i64, 4)
			anyT := pkg.AddInterfaceType("", nil)
			sigAny := pkg.AddFuncType(nil, []goir.TypeID{anyT}, directive.CallConvGo, false)

			// 1. Constant int64 -> any
			fbInt := pkg.NewFuncBuilder("example.com/cbox.BoxConstInt", sigAny)
			bi := fbInt.NewBlock()
			c42 := bi.AddConstInt(i64, 42)
			ri, _ := bi.AddMemOp(goir.OpMakeIface, fbInt.InitMem(), 0, 0, i64, []goir.TypeID{anyT}, c42.ID())
			bi.Set(goir.Ret(ri[0].ID()))
			pkg.AddFunc(fbInt)

			// 2. Duplicate constant int64 -> must reuse identical $cbox symbol
			fbInt2 := pkg.NewFuncBuilder("example.com/cbox.BoxConstIntDup", sigAny)
			bi2 := fbInt2.NewBlock()
			c42b := bi2.AddConstInt(i64, 42)
			ri2, _ := bi2.AddMemOp(goir.OpMakeIface, fbInt2.InitMem(), 0, 0, i64, []goir.TypeID{anyT}, c42b.ID())
			bi2.Set(goir.Ret(ri2[0].ID()))
			pkg.AddFunc(fbInt2)

			// 3. Constant bool -> any
			fbBool := pkg.NewFuncBuilder("example.com/cbox.BoxConstBool", sigAny)
			bb := fbBool.NewBlock()
			ct := bb.AddConstInt(boolT, 1)
			rb, _ := bb.AddMemOp(goir.OpMakeIface, fbBool.InitMem(), 0, 0, boolT, []goir.TypeID{anyT}, ct.ID())
			bb.Set(goir.Ret(rb[0].ID()))
			pkg.AddFunc(fbBool)

			// 4. Constant float32 / float64 -> any
			fbF32 := pkg.NewFuncBuilder("example.com/cbox.BoxConstF32", sigAny)
			bf32 := fbF32.NewBlock()
			cf32 := bf32.AddOp(goir.OpConstFloat, f32, ssa.NoValue, int64(math.Float32bits(1.5)), 0, 0)
			rf32, _ := bf32.AddMemOp(goir.OpMakeIface, fbF32.InitMem(), 0, 0, f32, []goir.TypeID{anyT}, cf32.ID())
			bf32.Set(goir.Ret(rf32[0].ID()))
			pkg.AddFunc(fbF32)

			fbF64 := pkg.NewFuncBuilder("example.com/cbox.BoxConstF64", sigAny)
			bf64 := fbF64.NewBlock()
			cf64 := bf64.AddOp(goir.OpConstFloat, f64, ssa.NoValue, int64(math.Float64bits(3.5)), 0, 0)
			rf64, _ := bf64.AddMemOp(goir.OpMakeIface, fbF64.InitMem(), 0, 0, f64, []goir.TypeID{anyT}, cf64.ID())
			bf64.Set(goir.Ret(rf64[0].ID()))
			pkg.AddFunc(fbF64)

			// 5. Constant string ("hello" and "") -> any
			fbStr := pkg.NewFuncBuilder("example.com/cbox.BoxConstStr", sigAny)
			bs := fbStr.NewBlock()
			cs := bs.AddConstString(strT, "hello")
			rs, _ := bs.AddMemOp(goir.OpMakeIface, fbStr.InitMem(), 0, 0, strT, []goir.TypeID{anyT}, cs.ID())
			bs.Set(goir.Ret(rs[0].ID()))
			pkg.AddFunc(fbStr)

			fbEmptyStr := pkg.NewFuncBuilder("example.com/cbox.BoxConstEmptyStr", sigAny)
			bes := fbEmptyStr.NewBlock()
			ces := bes.AddConstString(strT, "")
			res, _ := bes.AddMemOp(goir.OpMakeIface, fbEmptyStr.InitMem(), 0, 0, strT, []goir.TypeID{anyT}, ces.ID())
			bes.Set(goir.Ret(res[0].ID()))
			pkg.AddFunc(fbEmptyStr)

			// 6. Constant zero [4]int64 (32B <= 64B) -> any
			fbZero := pkg.NewFuncBuilder("example.com/cbox.BoxConstZeroArr", sigAny)
			bz := fbZero.NewBlock()
			cz := bz.AddOp(goir.OpConstZero, arr4, ssa.NoValue, 0, 0, 0)
			rz, _ := bz.AddMemOp(goir.OpMakeIface, fbZero.InitMem(), 0, 0, arr4, []goir.TypeID{anyT}, cz.ID())
			bz.Set(goir.Ret(rz[0].ID()))
			pkg.AddFunc(fbZero)

			// 7. Control: dynamic param int64 MUST still call runtime.convT
			sigDyn := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{anyT}, directive.CallConvGo, false)
			fbDyn := pkg.NewFuncBuilder("example.com/cbox.BoxDynInt", sigDyn)
			bd := fbDyn.NewBlock()
			rd, _ := bd.AddMemOp(goir.OpMakeIface, fbDyn.InitMem(), 0, 0, i64, []goir.TypeID{anyT}, fbDyn.Param(0))
			bd.Set(goir.Ret(rd[0].ID()))
			pkg.AddFunc(fbDyn)

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}

			findCBoxSym := func(fn *lir.Func) string {
				for bi := range fn.NumBlocks() {
					b := fn.Block(ssa.BlockID(bi))
					for vi := range b.NumValues() {
						v := b.Value(vi)
						if v.Op == lir.OpSymAddr && strings.Contains(v.AuxSym, ".$cbox.") {
							return v.AuxSym
						}
					}
				}
				return ""
			}

			for _, sym := range []string{
				"example.com/cbox.BoxConstInt",
				"example.com/cbox.BoxConstIntDup",
				"example.com/cbox.BoxConstBool",
				"example.com/cbox.BoxConstF32",
				"example.com/cbox.BoxConstF64",
				"example.com/cbox.BoxConstStr",
				"example.com/cbox.BoxConstEmptyStr",
				"example.com/cbox.BoxConstZeroArr",
			} {
				fn := cgu.Func(sym)
				if fn == nil {
					t.Fatalf("missing %s", sym)
				}
				if got := countLIRCalls(fn, "runtime.convT"); got != 0 {
					t.Fatalf("%s must not call runtime.convT, got %d", sym, got)
				}
				if got := countLIROp(fn, lir.OpStackAlloc); got != 0 {
					t.Fatalf("%s must not allocate stack box slot, got %d", sym, got)
				}
				if got := countCallPrefix(fn, "runtime.gcPush"); got != 0 {
					t.Fatalf("%s must not push GC shadow frame, got %d", sym, got)
				}
				if findCBoxSym(fn) == "" {
					t.Fatalf("%s expected static .$cbox. symbol address", sym)
				}
			}

			if s1, s2 := findCBoxSym(cgu.Func("example.com/cbox.BoxConstInt")), findCBoxSym(cgu.Func("example.com/cbox.BoxConstIntDup")); s1 != s2 {
				t.Fatalf("expected identical deduplicated $cbox symbol for duplicate int64(42), got %q vs %q", s1, s2)
			}
			if got := countLIRCalls(cgu.Func("example.com/cbox.BoxDynInt"), "runtime.convT"); got != 1 {
				t.Fatalf("BoxDynInt control must call runtime.convT once, got %d", got)
			}
		})
	}
}

func TestLowerInlineDirectPtrInterfaceCompare(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("example.com/ifcmp", spec.WordSize(), spec.PtrSize())
	boolT := pkg.AddBasicType(goir.TypeBool)
	anyT := pkg.AddInterfaceType("", nil)
	mSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	doerT := pkg.AddInterfaceType("example.com/ifcmp.Doer", []goir.MethodDesc{
		{Name: "Do", PkgPath: "example.com/ifcmp", SigID: mSig},
	})

	sigAny := pkg.AddFuncType([]goir.TypeID{anyT, anyT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbAny := pkg.NewFuncBuilder("example.com/ifcmp.EqAny", sigAny)
	b0 := fbAny.NewBlock()
	eq0 := b0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, fbAny.Param(0), fbAny.Param(1))
	b0.Set(goir.Ret(eq0.ID()))
	pkg.AddFunc(fbAny)

	sigDoer := pkg.AddFuncType([]goir.TypeID{doerT, doerT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbDoer := pkg.NewFuncBuilder("example.com/ifcmp.EqDoer", sigDoer)
	b1 := fbDoer.NewBlock()
	eq1 := b1.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, fbDoer.Param(0), fbDoer.Param(1))
	b1.Set(goir.Ret(eq1.ID()))
	pkg.AddFunc(fbDoer)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}

	hasFieldOff := func(fn *lir.Func, off int64) bool {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpFieldPtr && v.AuxInt == off {
					return true
				}
			}
		}
		return false
	}

	fnAny := cgu.Func("example.com/ifcmp.EqAny")
	if !hasFieldOff(fnAny, 2*spec.WordSize()+7) {
		t.Fatal("EqAny missing inline abi.Type.kind load for direct pointer fast path")
	}
	fnDoer := cgu.Func("example.com/ifcmp.EqDoer")
	if !hasFieldOff(fnDoer, spec.WordSize()) || !hasFieldOff(fnDoer, 2*spec.WordSize()+7) {
		t.Fatal("EqDoer missing inline itab.typ or abi.Type.kind load for direct pointer fast path")
	}
}

func TestLowerMathBitsLenAddSubAndAtomicLoadPtr(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("example.com/bitintr", spec.WordSize(), spec.PtrSize())
	intT := pkg.AddBasicType(goir.TypeInt)
	u64 := pkg.AddBasicType(goir.TypeUint64)
	u32 := pkg.AddBasicType(goir.TypeUint32)
	u16 := pkg.AddBasicType(goir.TypeUint16)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ptrUptr := pkg.AddPointerType(uptr)

	sig := pkg.AddFuncType(
		[]goir.TypeID{u64, u64, u64, u32, u16, u8, ptrUptr},
		[]goir.TypeID{intT, u64, uptr},
		directive.CallConvGo, false,
	)
	fb := pkg.NewFuncBuilder("example.com/bitintr.Run", sig)
	b := fb.NewBlock()
	l64, m1 := b.AddCall(fb.InitMem(), pkg.AddSymbol("math/bits.Len64"), []goir.TypeID{intT}, fb.Param(0))
	l32, m2 := b.AddCall(m1.ID(), pkg.AddSymbol("math/bits.Len32"), []goir.TypeID{intT}, fb.Param(3))
	l16, m3 := b.AddCall(m2.ID(), pkg.AddSymbol("math/bits.Len16"), []goir.TypeID{intT}, fb.Param(4))
	l8, m4 := b.AddCall(m3.ID(), pkg.AddSymbol("math/bits.Len8"), []goir.TypeID{intT}, fb.Param(5))
	addRes, m5 := b.AddCall(m4.ID(), pkg.AddSymbol("math/bits.Add64"), []goir.TypeID{u64, u64}, fb.Param(0), fb.Param(1), fb.Param(2))
	subRes, m6 := b.AddCall(m5.ID(), pkg.AddSymbol("math/bits.Sub64"), []goir.TypeID{u64, u64}, addRes[0].ID(), fb.Param(1), addRes[1].ID())
	p1, m7 := b.AddCall(m6.ID(), pkg.AddSymbol("sync/atomic.LoadPointer"), []goir.TypeID{uptr}, fb.Param(6))
	p2, _ := b.AddCall(m7.ID(), pkg.AddSymbol("internal/runtime/atomic.Loadp"), []goir.TypeID{uptr}, p1[0].ID())
	sumLen := b.AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, l64[0].ID(), l32[0].ID())
	sumLen = b.AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, sumLen.ID(), l16[0].ID())
	sumLen = b.AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, sumLen.ID(), l8[0].ID())
	sumU := b.AddOp(goir.OpAdd, u64, ssa.NoValue, 0, 0, 0, subRes[0].ID(), subRes[1].ID())
	b.Set(goir.Ret(sumLen.ID(), sumU.ID(), p2[0].ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}

	fn := cgu.Func("example.com/bitintr.Run")
	for _, sym := range []string{
		"math/bits.Len64", "math/bits.Len32", "math/bits.Len16", "math/bits.Len8",
		"math/bits.Add64", "math/bits.Sub64",
		"sync/atomic.LoadPointer", "internal/runtime/atomic.Loadp",
	} {
		if got := countLIRCalls(fn, sym); got != 0 {
			t.Fatalf("expected %s to lower inline, got %d calls", sym, got)
		}
	}
	if got := countLIROp(fn, lir.OpAtomicLoad); got != 2 {
		t.Fatalf("expected 2 inline OpAtomicLoad ops, got %d", got)
	}
}

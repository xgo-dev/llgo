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
	"github.com/xgo-dev/llgo/target"
)

func TestLowerMathBitsDivRemAMD64AndARM64(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		wantDiv64    bool
	}{
		{"linux", "amd64", true},
		{"darwin", "arm64", false},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("example.com/bitsdiv", spec.WordSize(), spec.PtrSize())
			u64T := pkg.AddBasicType(goir.TypeUint64)
			u32T := pkg.AddBasicType(goir.TypeUint32)
			uintT := pkg.AddBasicType(goir.TypeUint)

			// 1. Dynamic Div64 + Rem64 + Div + Rem + Div32 + Rem32.
			sig := pkg.AddFuncType([]goir.TypeID{u64T, u64T, u64T, u32T, u32T, u32T, uintT, uintT, uintT}, []goir.TypeID{u64T}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("example.com/bitsdiv.All", sig)
			b := fb.NewBlock()
			m := fb.InitMem()
			d64, m1 := b.AddCall(m, pkg.AddSymbol("math/bits.Div64"), []goir.TypeID{u64T, u64T}, fb.Param(0), fb.Param(1), fb.Param(2))
			r64, m2 := b.AddCall(m1.ID(), pkg.AddSymbol("math/bits.Rem64"), []goir.TypeID{u64T}, fb.Param(0), fb.Param(1), fb.Param(2))
			dw, m3 := b.AddCall(m2.ID(), pkg.AddSymbol("math/bits.Div"), []goir.TypeID{uintT, uintT}, fb.Param(6), fb.Param(7), fb.Param(8))
			rw, m4 := b.AddCall(m3.ID(), pkg.AddSymbol("math/bits.Rem"), []goir.TypeID{uintT}, fb.Param(6), fb.Param(7), fb.Param(8))
			d32, m5 := b.AddCall(m4.ID(), pkg.AddSymbol("math/bits.Div32"), []goir.TypeID{u32T, u32T}, fb.Param(3), fb.Param(4), fb.Param(5))
			r32, _ := b.AddCall(m5.ID(), pkg.AddSymbol("math/bits.Rem32"), []goir.TypeID{u32T}, fb.Param(3), fb.Param(4), fb.Param(5))

			s1 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, d64[0].ID(), d64[1].ID())
			s2 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, s1.ID(), r64[0].ID())
			dw0 := b.AddOp(goir.OpConvert, u64T, 0, 0, 0, 0, dw[0].ID())
			rw0 := b.AddOp(goir.OpConvert, u64T, 0, 0, 0, 0, rw[0].ID())
			d320 := b.AddOp(goir.OpConvert, u64T, 0, 0, 0, 0, d32[0].ID())
			r320 := b.AddOp(goir.OpConvert, u64T, 0, 0, 0, 0, r32[0].ID())
			s3 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, s2.ID(), dw0.ID())
			s4 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, s3.ID(), rw0.ID())
			s5 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, s4.ID(), d320.ID())
			s6 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, s5.ID(), r320.ID())
			b.Set(goir.Ret(s6.ID()))
			pkg.AddFunc(fb)

			// 2. Constant-operand fast paths on amd64: hi=0 -> pure 64-bit udiv/urem (zero overflow guard).
			sigC := pkg.AddFuncType([]goir.TypeID{u64T, u64T}, []goir.TypeID{u64T}, directive.CallConvGo, false)
			fbC := pkg.NewFuncBuilder("example.com/bitsdiv.ConstPaths", sigC)
			bc := fbC.NewBlock()
			c0 := bc.AddConstInt(u64T, 0)
			c10 := bc.AddConstInt(u64T, 10)
			dq, mc1 := bc.AddCall(fbC.InitMem(), pkg.AddSymbol("math/bits.Div64"), []goir.TypeID{u64T, u64T}, c0.ID(), fbC.Param(0), c10.ID())
			dr, _ := bc.AddCall(mc1.ID(), pkg.AddSymbol("math/bits.Rem64"), []goir.TypeID{u64T}, c0.ID(), fbC.Param(1), c10.ID())
			sum := bc.AddOp(goir.OpAdd, u64T, 0, 0, 0, 0, dq[0].ID(), dr[0].ID())
			bc.Set(goir.Ret(sum.ID()))
			pkg.AddFunc(fbC)
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}

			// Div32 and Rem32 must ALWAYS lower inline to widened i64 udiv/urem.
			if strings.Contains(ir, `@"math/bits.Div32"`) || strings.Contains(ir, `@"math/bits.Rem32"`) {
				t.Fatalf("Div32/Rem32 must lower inline:\n%s", ir)
			}
			if !strings.Contains(ir, "udiv i64") || !strings.Contains(ir, "urem i64") {
				t.Fatalf("expected widened i64 udiv/urem for Div32/Rem32:\n%s", ir)
			}
			if !strings.Contains(ir, `declare void @"runtime.panicdivide"(`) || !strings.Contains(ir, `declare void @"runtime.panicoverflow"(`) {
				t.Fatalf("expected cold noreturn panicdivide/panicoverflow decls:\n%s", ir)
			}

			allFn := cgu.Func("example.com/bitsdiv.All")
			if !allFn.Spec.HasAttr(lir.AttrNoUnwind) {
				t.Fatalf("All must carry AttrNoUnwind under pure-Go Tier-2 Return-Flag EH")
			}

			if tc.wantDiv64 {
				if strings.Contains(ir, `@"math/bits.Div64"`) || strings.Contains(ir, `@"math/bits.Rem64"`) ||
					strings.Contains(ir, `@"math/bits.Div"`) || strings.Contains(ir, `@"math/bits.Rem"`) {
					t.Fatalf("linux/amd64 must lower all 64-bit Div/Rem calls inline:\n%s", ir)
				}
				if got := strings.Count(ir, `asm "divq $4"`); got != 4 {
					t.Fatalf("linux/amd64 expected 4 divq inline asm ops (Div64/Rem64/Div/Rem), got %d:\n%s", got, ir)
				}
				constFn := cgu.Func("example.com/bitsdiv.ConstPaths")
				if countCallSym(constFn, "runtime.panicdivide") != 0 || countCallSym(constFn, "runtime.panicoverflow") != 0 {
					t.Fatalf("ConstPaths(hi=0, y=10) should elide all panic guards")
				}
			} else {
				if strings.Contains(ir, `asm "divq`) || strings.Contains(ir, "__udivti3") {
					t.Fatalf("darwin/arm64 must NOT emit divq or __udivti3:\n%s", ir)
				}
				if !strings.Contains(ir, `@"math/bits.Div64"`) || !strings.Contains(ir, `@"math/bits.Rem64"`) {
					t.Fatalf("darwin/arm64 should keep math/bits.Div64/Rem64 Go calls:\n%s", ir)
				}
			}
		})
	}
}

func TestLowerMathBitsDiv64DeferRecoverUsesInvoke(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/divrecover", spec.WordSize(), spec.PtrSize())
	u64T := pkg.AddBasicType(goir.TypeUint64)
	deferSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	deferFB := pkg.NewFuncBuilder("example.com/divrecover.SafeDiv64$defer1", deferSig)
	deferB := deferFB.NewBlock()
	deferB.Set(goir.Ret())
	pkg.AddFunc(deferFB)

	sig := pkg.AddFuncType([]goir.TypeID{u64T, u64T, u64T}, []goir.TypeID{u64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/divrecover.SafeDiv64", sig)
	b := fb.NewBlock()
	_, m1 := b.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, pkg.AddSymbol("example.com/divrecover.SafeDiv64$defer1"), 0, nil)
	res, m2 := b.AddCall(m1.ID(), pkg.AddSymbol("math/bits.Div64"), []goir.TypeID{u64T, u64T}, fb.Param(0), fb.Param(1), fb.Param(2))
	_, _ = b.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
	b.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/divrecover.SafeDiv64")
	if fn == nil {
		t.Fatal("missing SafeDiv64")
	}
	if !fn.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatal("SafeDiv64 must carry AttrNoUnwind under pure-Go Tier-2 Return-Flag EH")
	}
	var unwDivide, unwOverflow bool
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if !blockEndsWithRetFlagUnwind(fn, b) {
			continue
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.panicdivide" {
				unwDivide = true
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.panicoverflow" {
				unwOverflow = true
			}
		}
	}
	if !unwDivide || !unwOverflow {
		t.Fatalf("SafeDiv64 must route runtime.panicdivide (%v) and runtime.panicoverflow (%v) to Return-Flag defer unwind", unwDivide, unwOverflow)
	}
}

package prove

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestFormalProveVerifySoundnessAndBugInjection(t *testing.T) {
	t.Parallel()

	t.Run("PositiveGuardedSliceIndexAndConstArray", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/proveok", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		pi64 := pkg.AddPointerType(i64)
		slT := pkg.AddSliceType(i64)
		sig := pkg.AddFuncType([]goir.TypeID{slT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/proveok.Guarded", sig)
		b0 := fb.NewBlock()
		bNeg := fb.NewBlock()
		bIn := fb.NewBlock()
		bOut := fb.NewBlock()
		m0 := fb.InitMem()
		s, idx := fb.Param(0), fb.Param(1)
		c0 := b0.AddConstInt(i64, 0)
		ge0 := b0.AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, idx, c0.ID())
		b0.Set(goir.If(ge0.ID(), bNeg.BlockID(), bOut.BlockID()))

		slen := bNeg.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, s)
		ltLen := bNeg.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, idx, slen.ID())
		bNeg.Set(goir.If(ltLen.ID(), bIn.BlockID(), bOut.BlockID()))

		_, mBC := bIn.AddMemOp(goir.OpBoundsCheck, m0, 0, 0, 0, nil, idx, slen.ID())
		ep := bIn.AddOp(goir.OpIndexAddr, pi64, ssa.NoValue, 0, 0, 0, s, idx)
		ld, _ := bIn.AddMemOp(goir.OpLoad, mBC.ID(), 0, 0, 0, []goir.TypeID{i64}, ep.ID())
		bIn.Set(goir.Ret(ld[0].ID()))

		bOut.Set(goir.Ret(c0.ID()))
		pkg.AddFunc(fb)

		if err := Run(pkg, Options{}); err != nil {
			t.Fatalf("prove.Run: %v", err)
		}
		if err := VerifyPackage(pkg); err != nil {
			t.Fatalf("VerifyPackage failed on valid proved func: %v", err)
		}
	})

	t.Run("BugInject_UnguardedFlagInBounds", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/provebad1", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		slT := pkg.AddSliceType(i64)
		sig := pkg.AddFuncType([]goir.TypeID{slT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/provebad1.Unguarded", sig)
		b0 := fb.NewBlock()
		ep := b0.AddOp(goir.OpIndexAddr, pi64, ssa.NoValue, 0, 0, 0, fb.Param(0), fb.Param(1))
		ep.AddFlags(goir.FlagInBounds)
		ld, _ := b0.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ep.ID())
		b0.Set(goir.Ret(ld[0].ID()))
		pkg.AddFunc(fb)

		err := VerifyPackage(pkg)
		if err == nil || !strings.Contains(err.Error(), "without any dominating branch") {
			t.Fatalf("expected unguarded FlagInBounds error, got: %v", err)
		}
	})

	t.Run("BugInject_NegativeAndOutOfBoundsConstIndex", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/provebad2", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		arrT := pkg.AddArrayType(i64, 4)
		pArrT := pkg.AddPointerType(arrT)
		sig := pkg.AddFuncType([]goir.TypeID{pArrT}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fbNeg := pkg.NewFuncBuilder("example.com/provebad2.NegConst", sig)
		b0 := fbNeg.NewBlock()
		cNeg := b0.AddConstInt(i64, -1)
		ep := b0.AddOp(goir.OpIndexAddr, pi64, ssa.NoValue, 0, 0, 0, fbNeg.Param(0), cNeg.ID())
		ep.AddFlags(goir.FlagInBounds)
		ld, _ := b0.AddMemOp(goir.OpLoad, fbNeg.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ep.ID())
		b0.Set(goir.Ret(ld[0].ID()))
		fnNeg := pkg.AddFunc(fbNeg)

		if err := VerifyFunc(fnNeg); err == nil || !strings.Contains(err.Error(), "negative constant index") {
			t.Fatalf("expected negative constant index error, got: %v", err)
		}

		fbOOB := pkg.NewFuncBuilder("example.com/provebad2.OOBConst", sig)
		b1 := fbOOB.NewBlock()
		c4 := b1.AddConstInt(i64, 4)
		ep2 := b1.AddOp(goir.OpIndexAddr, pi64, ssa.NoValue, 0, 0, 0, fbOOB.Param(0), c4.ID())
		ep2.AddFlags(goir.FlagInBounds)
		ld2, _ := b1.AddMemOp(goir.OpLoad, fbOOB.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ep2.ID())
		b1.Set(goir.Ret(ld2[0].ID()))
		fnOOB := pkg.AddFunc(fbOOB)

		if err := VerifyFunc(fnOOB); err == nil || !strings.Contains(err.Error(), "out of bounds [0, 4)") {
			t.Fatalf("expected OOB constant index error, got: %v", err)
		}
	})

	t.Run("BugInject_FlagNonNilOnConstNil", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/provebadnil", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/provebadnil.BadNil", sig)
		b0 := fb.NewBlock()
		nilPtr := fb.AddConstNil(b0.BlockID(), pi64)
		ld, _ := b0.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, nilPtr)
		ld[0].Arg(0).AddFlags(goir.FlagNonNil)
		b0.Set(goir.Ret(ld[0].ID()))
		pkg.AddFunc(fb)

		if err := VerifyPackage(pkg); err == nil || !strings.Contains(err.Error(), "constant nil") {
			t.Fatalf("expected FlagNonNil on const nil error, got: %v", err)
		}
	})

	t.Run("BugInject_NonDominatingFactAndCorruptedRanges", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/provefacts", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		i8 := pkg.AddBasicType(goir.TypeInt8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		slT := pkg.AddSliceType(i64)
		sig := pkg.AddFuncType([]goir.TypeID{boolT, slT, i64, i8}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/provefacts.Branch", sig)
		b0 := fb.NewBlock()
		bThen := fb.NewBlock()
		bElse := fb.NewBlock()
		m0 := fb.InitMem()
		cond, s, idx, small := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)
		slen := b0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, s)
		scap := b0.AddOp(goir.OpSliceCap, i64, ssa.NoValue, 0, 0, 0, s)
		b0.Set(goir.If(cond, bThen.BlockID(), bElse.BlockID()))

		// Value defined strictly in bThen (does NOT dominate bElse).
		c1 := bThen.AddConstInt(i64, 1)
		thenVal := bThen.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, idx, c1.ID())
		bThen.Set(goir.Ret(thenVal.ID()))

		_, mBC := bElse.AddMemOp(goir.OpBoundsCheck, m0, 0, 0, 0, nil, idx, slen.ID())
		bcID := mBC.ID()
		bElse.Set(goir.Ret(idx))
		fn := pkg.AddFunc(fb)

		dt := fn.DomTree()
		posOf := buildValuePosMap(fn, dt.RPO())
		bcPos := posOf[bcID]

		// 1. Non-dominating fact from sibling bThen leaked into bElse.
		ft1 := newFactsTable(fn)
		ft1.tightenRange(slen.ID(), 0, 100)
		ft1.bounds[thenVal.ID()] = intRange{0, 10}
		ft1.tightenRange(idx, 0, 5)
		ft1.addRel(idx, slen.ID(), true, false)
		w := CheckWitness{Kind: WitnessBoundsCheck, Block: bElse.BlockID(), Pos: bcPos, Site: bcID, Arg0: idx, Arg1: slen.ID()}
		if err := verifyFactsAndWitnessInScope(fn, dt, posOf, ft1, w); err == nil || !strings.Contains(err.Error(), "non-dominating signed bound") {
			t.Fatalf("expected non-dominating bound error, got: %v", err)
		}

		// 2. Signed bounds check eliminated with idx < len but MISSING non-negativity (idx >= 0).
		ft2 := newFactsTable(fn)
		ft2.tightenRange(slen.ID(), 0, 100)
		ft2.addRel(idx, slen.ID(), true, false)
		if err := verifyFactsAndWitnessInScope(fn, dt, posOf, ft2, w); err == nil || !strings.Contains(err.Error(), "without non-negative proof") {
			t.Fatalf("expected missing non-negative proof error, got: %v", err)
		}

		// 3. Corrupted negative lower bound on OpSliceLen.
		ft3 := newFactsTable(fn)
		ft3.tightenRange(idx, 0, 5)
		ft3.addRel(idx, slen.ID(), true, false)
		ft3.bounds[slen.ID()] = intRange{-5, 10}
		if err := verifyFactsAndWitnessInScope(fn, dt, posOf, ft3, w); err == nil || !strings.Contains(err.Error(), "negative lower bound") {
			t.Fatalf("expected negative length lower bound error, got: %v", err)
		}

		// 4. Out-of-type range on int8.
		ft4 := newFactsTable(fn)
		ft4.tightenRange(slen.ID(), 0, 100)
		ft4.bounds[small] = intRange{0, 300}
		ft4.tightenRange(idx, 0, 5)
		ft4.addRel(idx, slen.ID(), true, false)
		if err := verifyFactsAndWitnessInScope(fn, dt, posOf, ft4, w); err == nil || !strings.Contains(err.Error(), "exceeds type") {
			t.Fatalf("expected int8 type range error, got: %v", err)
		}

		// 5. Inconsistent slice len > cap.
		ft5 := newFactsTable(fn)
		ft5.setSliceLen(s, slen.ID())
		ft5.setSliceCap(s, scap.ID())
		ft5.bounds[slen.ID()] = intRange{10, 20}
		ft5.bounds[scap.ID()] = intRange{0, 5}
		ft5.tightenRange(idx, 0, 5)
		ft5.addRel(idx, slen.ID(), true, false)
		if err := verifyFactsAndWitnessInScope(fn, dt, posOf, ft5, w); err == nil || !strings.Contains(err.Error(), "inconsistent slice len") {
			t.Fatalf("expected inconsistent len > cap error, got: %v", err)
		}

		// 6. Bogus ivFact attached to non-loop-header block.
		badIV := map[ssa.BlockID][]indVarFact{
			bElse.BlockID(): {{iv: idx, hasMin: true, minVal: 0}},
		}
		if err := verifyIndVarFacts(fn, dt, fn.Loops(), badIV); err == nil || !strings.Contains(err.Error(), "non-loop-header") {
			t.Fatalf("expected non-loop-header ivFact error, got: %v", err)
		}
	})
}

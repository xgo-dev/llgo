// Formal Verification (Group 8 - Large Aggregate Lowering Shape Gate):
// Exercises production `(*lir.CGU).VerifyAggregateLimit(lower.MaxScalarAggregateBytes)`
// to enforce llgo2's large-aggregate lowering contract on real `*lir.CGU` IR:
//   - Large arrays and structs above `lower.MaxScalarAggregateBytes` (64 B,
//     e.g. `[4096]uint64` = 32 KiB) MUST be manipulated and passed by address
//     via `OpMemcpy`/`OpMemmove`, `OpMemset`, `OpGEP`/`OpFieldPtr`, and
//     `sret`/`byval` `PhysPtr` parameters — NEVER materialized as oversized SSA
//     aggregate values in signatures, `OpLoad`/`OpStore`/`OpPhi`/`OpSelect`/
//     `OpInsertValue`/`OpSelectN`, `OpCall`/`OpCallIndirect` operands or
//     results, or `BlockRet` (which trigger pathological LLVM scalarization
//     blowups in compile time and compiler peak RSS).
//   - Negative mutants: loading/storing a 32 KiB `[4096]uint64` by value OR
//     passing/returning it by value through `OpCall` passes generic structural
//     `CGU.Verify()` yet is immediately rejected by `CGU.VerifyAggregateLimit`.
package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestFormalGroup8_LargeAggregateLoweringShape verifies by-address lowering
// shape on a 32 KiB `[4096]uint64` copy, zero, and indexed field read via
// production (*lir.CGU).VerifyAggregateLimit(lower.MaxScalarAggregateBytes),
// and confirms both by-value load/store and by-value OpCall mutants are rejected.
func TestFormalGroup8_LargeAggregateLoweringShape(t *testing.T) {
	buildLargeArrayCGU := func(mutantLoadByValue bool) *lir.CGU {
		cgu := lir.NewCGU("formal.largeagg.lir", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i8 := cgu.AddType(lir.PhysI8, 1, 1)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		bigArr := cgu.AddArrayType(i64, 4096) // 32,768 bytes >> 64 B

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.largeagg.CopyZeroRead",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64}},
				Results: []lir.TypeID{i64},
			},
		})
		b0 := f.AddBlock()
		dst := f.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
		src := f.AddValue(b0, lir.OpParam, ptrT, 1, "src")
		idx := f.AddValue(b0, lir.OpParam, i64, 2, "idx")
		nBytes := f.AddValue(b0, lir.OpConstInt, i64, 4096*8, "")
		zeroByte := f.AddValue(b0, lir.OpConstInt, i8, 0, "")

		if mutantLoadByValue {
			// Mutant 1: loads and stores the entire 32 KiB `[4096]uint64` by value!
			aggVal := f.AddValue(b0, lir.OpLoad, bigArr, 8, "", src)
			_ = f.AddValue(b0, lir.OpStore, voidT, 8, "", dst, aggVal)
		} else {
			// Reference: by-address copy (`OpMemmove`), zero (`OpMemset`), and scalar element read (`OpGEP` + `OpLoad(i64)`).
			_ = f.AddValue(b0, lir.OpMemmove, voidT, 8, "", dst, src, nBytes)
			_ = f.AddValue(b0, lir.OpMemset, voidT, 8, "", src, zeroByte, nBytes)
		}
		elemPtr := f.AddValue(b0, lir.OpGEP, ptrT, 8, "", dst, idx)
		elemVal := f.AddValue(b0, lir.OpLoad, i64, 8, "", elemPtr)
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{elemVal}, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify failed: %v", err)
		}
		return cgu
	}

	t.Run("ValidByAddressCopyZeroAndRead", func(t *testing.T) {
		cgu := buildLargeArrayCGU(false)
		if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
			t.Fatalf("valid by-address large aggregate LIR rejected: %v", err)
		}
	})

	t.Run("Mutant_ByValueOversizedAggregateLoadRejected", func(t *testing.T) {
		cgu := buildLargeArrayCGU(true)
		err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes)
		if err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject 32 KiB by-value OpLoad mutant")
		}
		t.Logf("oversized aggregate load mutant rejected cleanly: %v", err)
	})

	t.Run("Mutant_ByValueOversizedAggregateCallRejected", func(t *testing.T) {
		cgu := lir.NewCGU("formal.largeagg.call.lir", 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		bigArr := cgu.AddArrayType(i64, 4096) // 32,768 bytes >> 64 B

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.largeagg.CallByVal",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}},
				Results: []lir.TypeID{i64},
			},
		})
		b0 := f.AddBlock()
		// Mutant 2: OpCall materializes a 32 KiB aggregate return value by value!
		_ = f.AddValue(b0, lir.OpCall, bigArr, 0, "ext.MakeBigArr")
		zero := f.AddValue(b0, lir.OpConstInt, i64, 0, "")
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{zero}, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify failed on call mutant: %v", err)
		}
		err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes)
		if err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject 32 KiB by-value OpCall result mutant")
		}
		t.Logf("oversized aggregate call mutant rejected cleanly: %v", err)
	})

	t.Run("Mutant_ByValueOversizedInlineAsmResultRejected", func(t *testing.T) {
		cgu := lir.NewCGU("formal.largeagg.asm.lir", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		// 9 x i64 = 72 bytes (> 64 B scalar aggregate ceiling).
		bigStruct := cgu.AddStructType(72, 8, false, i64, i64, i64, i64, i64, i64, i64, i64, i64)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.largeagg.AsmByVal",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		// Mutant 3: OpInlineAsm materializes a 72-byte aggregate SSA result!
		_ = f.AddValue(b0, lir.OpInlineAsm, bigStruct, 0, "nop")
		zero := f.AddValue(b0, lir.OpConstInt, i64, 0, "")
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{zero}, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify failed on inline-asm mutant: %v", err)
		}
		err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes)
		if err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject 72 B OpInlineAsm aggregate SSA result")
		}
		t.Logf("oversized aggregate inline-asm mutant rejected cleanly: %v", err)
	})

	t.Run("Mutant_UnderSizedStructContaining72BArrayRejected", func(t *testing.T) {
		cgu := lir.NewCGU("formal.largeagg.liesize.lir", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		arr9 := cgu.AddArrayType(i64, 9) // 72 bytes
		// Mutant 4: struct declares size=8 even though its sole [9]i64 field requires 72 B!
		lyingStruct := cgu.AddStructType(8, 8, false, arr9)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.largeagg.LyingStruct",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		_ = f.AddValue(b0, lir.OpInlineAsm, lyingStruct, 0, "nop")
		zero := f.AddValue(b0, lir.OpConstInt, i64, 0, "")
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{zero}, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject struct declaring size=8 with 72 B [9]i64 field")
		}
		if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject struct declaring size=8 with 72 B [9]i64 field")
		}
	})

	t.Run("Mutant_OverflowingArraySizeRejected", func(t *testing.T) {
		cgu := lir.NewCGU("formal.largeagg.overflow.lir", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		// Mutant 5: 8 * (1<<61) wraps int64 multiplication to 0 if unchecked!
		overflowArr := cgu.AddArrayType(i64, int64(1)<<61)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.largeagg.OverflowArr",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		_ = f.AddValue(b0, lir.OpInlineAsm, overflowArr, 0, "nop")
		zero := f.AddValue(b0, lir.OpConstInt, i64, 0, "")
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{zero}, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject overflowing [1<<61]i64 array type")
		}
		if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject overflowing [1<<61]i64 array type")
		}
	})

	t.Run("RealLowerRun_32KiBArrayByAddress", func(t *testing.T) {
		pkg := goir.NewPackage("formal.largeagg.goir", 8, 8)
		u64T := pkg.AddBasicType(goir.TypeUint64)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		bigArrT := pkg.AddArrayType(u64T, 4096) // 32,768 bytes >> 64 B ceiling
		ptrBigArr := pkg.AddPointerType(bigArrT)
		ptrU64 := pkg.AddPointerType(u64T)

		sig := pkg.AddFuncType([]goir.TypeID{ptrBigArr, ptrBigArr, i64T}, []goir.TypeID{u64T}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("formal.largeagg.goir.CopyZeroRead", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		dst := fb.Param(0)
		src := fb.Param(1)
		idx := fb.Param(2)

		_, m1 := b0.AddMemOp(goir.OpMemCopy, m0, 4096*8, 0, 0, nil, dst, src)
		_, m2 := b0.AddMemOp(goir.OpMemZero, m1.ID(), 4096*8, 0, 0, nil, src)
		elemPtr := b0.AddOp(goir.OpIndexAddr, ptrU64, ssa.NoValue, 0, 0, 0, dst, idx)
		elemVal, _ := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{u64T}, elemPtr.ID())
		b0.Set(goir.Ret(elemVal[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("real lower.Run failed on 32 KiB array package: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify failed on real lower.Run output: %v", err)
		}
		if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
			t.Fatalf("CGU.VerifyAggregateLimit(%d) failed on real lower.Run output: %v", lower.MaxScalarAggregateBytes, err)
		}

		f := cgu.Func("formal.largeagg.goir.CopyZeroRead")
		if f == nil {
			t.Fatal("missing lowered formal.largeagg.goir.CopyZeroRead")
		}
		if got := countOp(f, lir.OpMemmove); got < 1 {
			t.Fatalf("expected >= 1 OpMemmove for 32 KiB OpMemCopy, got %d", got)
		}
		if got := countOp(f, lir.OpMemset); got < 1 {
			t.Fatalf("expected >= 1 OpMemset for 32 KiB OpMemZero, got %d", got)
		}
		if got := countOp(f, lir.OpGEP); got < 1 {
			t.Fatalf("expected >= 1 OpGEP for indexed element read, got %d", got)
		}
	})
}

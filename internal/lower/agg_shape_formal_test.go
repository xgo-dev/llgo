// Formal Verification (Group 8 - Large Aggregate Lowering Shape Gate):
// Enforces llgo2's large-aggregate lowering contract on real `*lir.CGU` IR:
//   - Large arrays and structs above the scalar-SROA threshold (e.g. > 64 B,
//     such as `[4096]uint64` = 32 KiB) MUST be manipulated by address via
//     `OpMemcpy`/`OpMemmove`, `OpMemset`, and `OpGEP`/`OpFieldPtr` + scalar loads,
//     NEVER materialized as huge SSA aggregate values in `OpLoad`/`OpStore`/
//     `OpPhi`/`OpSelect` (which trigger pathological LLVM scalarization blowups
//     in compile time and compiler peak RSS).
//   - Negative mutant: loading a 32 KiB `[4096]uint64` by value (`OpLoad` of
//     `PhysArray`) passes generic `CGU.Verify()` yet is immediately rejected by
//     `verifyNoOversizedAggregateSSA`.
package lower_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const maxScalarAggregateBytes = 64

// verifyNoOversizedAggregateSSA walks a real `*lir.Func` and rejects any
// by-value SSA aggregate (`PhysArray` / `PhysStruct`) exceeding maxBytes in
// load/store/phi/select/insert instructions.
func verifyNoOversizedAggregateSSA(cgu *lir.CGU, f *lir.Func, maxBytes int64) error {
	for bi := range f.NumBlocks() {
		b := f.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := f.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpLoad, lir.OpPhi, lir.OpSelect, lir.OpInsertValue:
				pt := cgu.Type(v.TypeID)
				if pt.IsAggregate() && pt.Size() > maxBytes {
					return fmt.Errorf("%s %s %s: %v materializes oversized aggregate %s (%d B > %d B limit); use by-address OpMemcpy/OpMemmove/OpMemset/OpGEP",
						f.Spec.Sym, b.BlockID(), v.ID, v.Op, pt, pt.Size(), maxBytes)
				}
			case lir.OpStore:
				if v.NumArgs() >= 2 {
					val := f.Value(v.ArgID(1))
					pt := cgu.Type(val.TypeID)
					if pt.IsAggregate() && pt.Size() > maxBytes {
						return fmt.Errorf("%s %s %s: OpStore writes oversized aggregate %s (%d B > %d B limit); use OpMemcpy/OpMemmove/OpMemset",
							f.Spec.Sym, b.BlockID(), v.ID, pt, pt.Size(), maxBytes)
					}
				}
			}
		}
	}
	return nil
}

// TestFormalGroup8_LargeAggregateLoweringShape verifies by-address lowering
// shape on a 32 KiB `[4096]uint64` copy, zero, and indexed field read, and
// confirms a by-value aggregate-load mutant is rejected.
func TestFormalGroup8_LargeAggregateLoweringShape(t *testing.T) {
	buildLargeArrayCGU := func(mutantLoadByValue bool) (*lir.CGU, *lir.Func) {
		cgu := lir.NewCGU("formal.largeagg.lir")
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
			// Mutant: loads and stores the entire 32 KiB `[4096]uint64` by value!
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
		return cgu, f
	}

	t.Run("ValidByAddressCopyZeroAndRead", func(t *testing.T) {
		cgu, f := buildLargeArrayCGU(false)
		if err := verifyNoOversizedAggregateSSA(cgu, f, maxScalarAggregateBytes); err != nil {
			t.Fatalf("valid by-address large aggregate LIR rejected: %v", err)
		}
	})

	t.Run("Mutant_ByValueOversizedAggregateLoadRejected", func(t *testing.T) {
		cgu, f := buildLargeArrayCGU(true)
		err := verifyNoOversizedAggregateSSA(cgu, f, maxScalarAggregateBytes)
		if err == nil {
			t.Fatal("oversized aggregate shape checker failed to reject 32 KiB by-value OpLoad mutant")
		}
		t.Logf("oversized aggregate mutant rejected cleanly: %v", err)
	})
}

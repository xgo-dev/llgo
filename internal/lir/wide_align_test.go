package lir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

func TestLLVMWideAlignLayoutHelpers(t *testing.T) {
	build := func(wide int64) (*lir.CGU, lir.TypeID, lir.TypeID) {
		cgu := lir.NewCGU("lir.widealign", 4)
		if wide != 0 {
			cgu.SetLLVMWideAlign(wide)
		}
		i32 := cgu.AddType(lir.PhysI32, 4, 4)
		i64 := cgu.AddType(lir.PhysI64, 8, 4)
		return cgu, i32, i64
	}

	// Default (x86/wasm) keeps the historical rule: no 64-bit widening.
	cgu, i32, i64 := build(0)
	if got := cgu.Type(i64).LLVMNaturalAlign(); got != 4 {
		t.Fatalf("default i64 LLVMNaturalAlign = %d, want 4", got)
	}
	if got := cgu.Type(i64).LLVMAllocSize(); got != 8 {
		t.Fatalf("default i64 LLVMAllocSize = %d, want 8", got)
	}
	plan := cgu.PlanGoLayoutStruct(12, 4, []int64{0, 4}, []lir.TypeID{i32, i64}, false)
	if plan.Packed || len(plan.Fields) != 2 || plan.PhysIdx[1] != 1 {
		t.Fatalf("default {i32,i64} plan = %+v, want natural unpacked", plan)
	}

	// Wide (RV32/Xtensa): i64 aligns to 8 in LLVM while Go offset stays 4,
	// so the Go layout must use the explicit-padding packed form.
	cgu, i32, i64 = build(8)
	if got := cgu.Type(i64).LLVMNaturalAlign(); got != 8 {
		t.Fatalf("wide i64 LLVMNaturalAlign = %d, want 8", got)
	}
	if got := cgu.Type(i64).LLVMAllocSize(); got != 8 {
		t.Fatalf("wide i64 LLVMAllocSize = %d, want 8", got)
	}
	// An unpacked {i32,i64} has LLVM alloc size 16 despite LIR size 12.
	bad := cgu.AddStructType(12, 4, false, i32, i64)
	if got := cgu.Type(bad).LLVMAllocSize(); got != 16 {
		t.Fatalf("wide unpacked {i32,i64} LLVMAllocSize = %d, want 16", got)
	}
	if got := cgu.Type(bad).FieldOffset(1); got != 8 {
		t.Fatalf("wide unpacked {i32,i64} FieldOffset(1) = %d, want 8", got)
	}
	plan = cgu.PlanGoLayoutStruct(12, 4, []int64{0, 4}, []lir.TypeID{i32, i64}, false)
	if !plan.Packed || plan.Size != 12 || plan.Align != 4 || len(plan.Fields) != 2 || plan.Fields[1].TypeID != i64 || plan.PhysIdx[1] != 1 {
		t.Fatalf("wide Go-layout plan = %+v, want packed {i32,i64}", plan)
	}

	// When Go offsets already agree with LLVM's natural alignment, keep the
	// unpacked form; forcing packed inserts the explicit gap instead.
	plan = cgu.PlanGoLayoutStruct(16, 8, []int64{0, 8}, []lir.TypeID{i32, i64}, false)
	if plan.Packed || len(plan.Fields) != 2 || plan.PhysIdx[1] != 1 {
		t.Fatalf("wide natural plan = %+v, want unpacked {i32,i64}", plan)
	}
	plan = cgu.PlanGoLayoutStruct(16, 8, []int64{0, 8}, []lir.TypeID{i32, i64}, true)
	if !plan.Packed || len(plan.Fields) != 3 || !plan.Fields[1].IsPadding || plan.Fields[1].PadBytes != 4 || plan.PhysIdx[1] != 2 {
		t.Fatalf("forced packed plan = %+v, want <{i32,[4 x i8],i64}>", plan)
	}
}

func TestLLVMWideAlignSetterAndVerify(t *testing.T) {
	cgu := lir.NewCGU("lir.widealign.verify", 4)
	for _, bad := range []int64{-1, 3} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("SetLLVMWideAlign(%d) did not panic", bad)
				}
			}()
			cgu.SetLLVMWideAlign(bad)
		}()
	}
	cgu.SetLLVMWideAlign(8)
	if cgu.LLVMWideAlign() != 8 {
		t.Fatalf("LLVMWideAlign = %d, want 8", cgu.LLVMWideAlign())
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	cp := cgu.CloneMutable()
	if cp.LLVMWideAlign() != 8 {
		t.Fatalf("CloneMutable LLVMWideAlign = %d, want 8", cp.LLVMWideAlign())
	}
}

package cabi

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

func TestWide64PhysTypeAndCABILayout(t *testing.T) {
	cgu := lir.NewCGU("cabi.wide64", 4)
	cgu.SetLLVMWideAlign(8)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 4)

	// A mismatched unpacked Go-layout {i32,i64} must not be used as-is:
	// LLVM's natural layout puts i64 at offset 8 and allocates 16 bytes,
	// not the Go 12-byte layout.
	bad := cgu.AddStructType(12, 4, false, i32, i64)
	bpt := cgu.Type(bad)
	if got := bpt.LLVMNaturalAlign(); got != 8 {
		t.Fatalf("mismatched {i32,i64} LLVMNaturalAlign = %d, want 8", got)
	}
	if got := bpt.LLVMAllocSize(); got != 16 {
		t.Fatalf("mismatched {i32,i64} LLVMAllocSize = %d, want 16", got)
	}
	if got := bpt.FieldOffset(1); got != 8 {
		t.Fatalf("mismatched {i32,i64} field 1 offset = %d, want 8", got)
	}

	// A valid unpacked wide-layout struct {i64,i32} (HostLayout-like align8)
	// keeps offset 8 and LLVM alignment 8 through the C ABI model.
	valid := cgu.AddStructType(16, 8, false, i64, i32)
	ct := FromLIRType(cgu, valid, lir.SignUnknown)
	if ct.Size != 16 || ct.Align != 8 || len(ct.Fields) != 2 {
		t.Fatalf("CABI valid struct = size %d align %d fields %d, want 16/8/2", ct.Size, ct.Align, len(ct.Fields))
	}
	if ct.Fields[1].Offset != 8 {
		t.Fatalf("CABI valid struct field 1 offset = %d, want 8", ct.Fields[1].Offset)
	}
	// Scalar i64/f64 use the LLVM ABI alignment 8 (not Go's scalar align 4).
	for _, tid := range []lir.TypeID{i64, f64} {
		sc := FromLIRType(cgu, tid, lir.SignUnknown)
		if sc.Align != 8 {
			t.Fatalf("CABI scalar %v align = %d, want 8", sc.Kind, sc.Align)
		}
	}

	// The RV32/Xtensa packed complex128 shape: size 16, fields at 0 and 8.
	c128 := cgu.AddStructType(16, 4, true, f64, f64)
	zpt := cgu.Type(c128)
	if zpt.LLVMNaturalAlign() != 1 || zpt.LLVMAllocSize() != 16 ||
		zpt.FieldOffset(1) != 8 {
		t.Fatalf("packed complex128 = natural %d alloc %d off(1) %d, want 1/16/8",
			zpt.LLVMNaturalAlign(), zpt.LLVMAllocSize(), zpt.FieldOffset(1))
	}
	cz := FromLIRType(cgu, c128, lir.SignUnknown)
	if cz.Size != 16 || cz.Align != 4 || len(cz.Fields) != 2 || cz.Fields[1].Offset != 8 {
		t.Fatalf("CABI complex128 = size %d align %d fields %d off1 %d, want 16/4/2/8",
			cz.Size, cz.Align, len(cz.Fields), cz.Fields[1].Offset)
	}
}

package typelayout_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerStructTrailingZeroSizedFieldPadding(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("example.com/trailingzero", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	u64 := pkg.AddBasicType(goir.TypeUint64)
	c128 := pkg.AddBasicType(goir.TypeComplex128)
	emptyT := pkg.AddStructType("example.com/trailingzero.empty", nil)

	// S2 = struct { F1 uint64; F2 empty } has Go ABI size 16 (trailing zero-sized pad).
	s2T := pkg.AddStructType("example.com/trailingzero.S2", []goir.FieldDesc{
		{Name: "F1", PkgPath: "example.com/trailingzero", TypeID: u64, Offset: 0},
		{Name: "F2", PkgPath: "example.com/trailingzero", TypeID: emptyT, Offset: 8},
	})
	// S1 = struct { F1 complex128; F2 S2; F3 uint64 } has Go ABI size 40 with F3 at offset 32.
	s1T := pkg.AddStructType("example.com/trailingzero.S1", []goir.FieldDesc{
		{Name: "F1", PkgPath: "example.com/trailingzero", TypeID: c128, Offset: 0},
		{Name: "F2", PkgPath: "example.com/trailingzero", TypeID: s2T, Offset: 16},
		{Name: "F3", PkgPath: "example.com/trailingzero", TypeID: u64, Offset: 32},
	})
	// SmallTrailing = struct { A byte; B empty } has Go ABI size 2, align 1.
	smallTrailT := pkg.AddStructType("example.com/trailingzero.SmallTrail", []goir.FieldDesc{
		{Name: "A", PkgPath: "example.com/trailingzero", TypeID: u8, Offset: 0},
		{Name: "B", PkgPath: "example.com/trailingzero", TypeID: emptyT, Offset: 1},
	})
	// NormalPad = struct { A uint64; B byte } has natural alignment padding to 16 (no trailing zero field).
	normalPadT := pkg.AddStructType("example.com/trailingzero.NormalPad", []goir.FieldDesc{
		{Name: "A", PkgPath: "example.com/trailingzero", TypeID: u64, Offset: 0},
		{Name: "B", PkgPath: "example.com/trailingzero", TypeID: u8, Offset: 8},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/trailingzero", 8)
	m := typelayout.NewMapper(pkg, cgu, spec)

	s2Phys, err := m.LowerMemType(s2T)
	if err != nil {
		t.Fatalf("LowerMemType(S2): %v", err)
	}
	s2PT := cgu.Type(s2Phys)
	if s2PT.IsPacked() || s2PT.Size() != 16 || s2PT.Align() != 8 || s2PT.NumFields() != 3 {
		t.Fatalf("S2 phys = packed:%v size:%d align:%d fields:%d, want packed:false size:16 align:8 fields:3",
			s2PT.IsPacked(), s2PT.Size(), s2PT.Align(), s2PT.NumFields())
	}
	if !s2PT.IsPaddingField(2) || cgu.Type(s2PT.FieldID(2)).Size() != 8 {
		t.Fatalf("S2 trailing pad field: isPad=%v size=%d, want true / 8",
			s2PT.IsPaddingField(2), cgu.Type(s2PT.FieldID(2)).Size())
	}

	s1Phys, err := m.LowerMemType(s1T)
	if err != nil {
		t.Fatalf("LowerMemType(S1): %v", err)
	}
	s1PT := cgu.Type(s1Phys)
	if s1PT.Size() != 40 || s1PT.FieldOffset(2) != 32 {
		t.Fatalf("S1 phys size=%d F3.offset=%d, want 40 / 32", s1PT.Size(), s1PT.FieldOffset(2))
	}

	smallPhys, err := m.LowerMemType(smallTrailT)
	if err != nil {
		t.Fatalf("LowerMemType(SmallTrail): %v", err)
	}
	smallPT := cgu.Type(smallPhys)
	if smallPT.IsPacked() || smallPT.Size() != 2 || smallPT.Align() != 1 || !smallPT.IsPaddingField(2) {
		t.Fatalf("SmallTrail phys = packed:%v size:%d align:%d pad2:%v, want false / 2 / 1 / true",
			smallPT.IsPacked(), smallPT.Size(), smallPT.Align(), smallPT.IsPaddingField(2))
	}

	normalPhys, err := m.LowerMemType(normalPadT)
	if err != nil {
		t.Fatalf("LowerMemType(NormalPad): %v", err)
	}
	normalPT := cgu.Type(normalPhys)
	if normalPT.IsPacked() || normalPT.Size() != 16 || normalPT.NumFields() != 2 {
		t.Fatalf("NormalPad phys = packed:%v size:%d fields:%d, want false / 16 / 2",
			normalPT.IsPacked(), normalPT.Size(), normalPT.NumFields())
	}
}

func llvmAllocSize(cgu *lir.CGU, tid lir.TypeID) int64 {
	pt := cgu.Type(tid)
	switch pt.Kind() {
	case lir.PhysArray:
		return pt.ArrayLen() * llvmAllocSize(cgu, pt.Elem().ID())
	case lir.PhysStruct:
		var off int64
		for i := range pt.NumFields() {
			ft := pt.FieldType(i)
			if !pt.IsPacked() {
				off = typelayout.AlignUp(off, ft.LLVMNaturalAlign())
			}
			off += llvmAllocSize(cgu, ft.ID())
		}
		if pt.IsPacked() {
			return off
		}
		return typelayout.AlignUp(off, pt.LLVMNaturalAlign())
	default:
		return pt.Size()
	}
}

func TestLowerOverAlignedStructAndNestedPadding(t *testing.T) {
	t.Run("OverAligned64BAndNested", func(t *testing.T) {
		spec, err := target.Resolve("darwin", "arm64", "")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
		pkg := goir.NewPackage("example.com/overalign", 8, 8)
		u8 := pkg.AddBasicType(goir.TypeUint8)
		u64 := pkg.AddBasicType(goir.TypeUint64)
		sentinelT := pkg.AddAlignedStructType("example.com/overalign.Sentinel", 64, []goir.FieldDesc{
			{Name: "v", PkgPath: "example.com/overalign", TypeID: u64, Offset: 0},
		})
		arrT := pkg.AddArrayType(sentinelT, 16)
		outerT := pkg.AddStructType("example.com/overalign.Outer", []goir.FieldDesc{
			{Name: "A", PkgPath: "example.com/overalign", TypeID: u8, Offset: 0},
			{Name: "B", PkgPath: "example.com/overalign", TypeID: sentinelT, Offset: 64},
		})
		pkg.Freeze()

		cgu := lir.NewCGU("example.com/overalign", 8)
		m := typelayout.NewMapper(pkg, cgu, spec)

		sentPhys, err := m.LowerMemType(sentinelT)
		if err != nil {
			t.Fatalf("LowerMemType(Sentinel): %v", err)
		}
		if got := llvmAllocSize(cgu, sentPhys); got != 64 {
			t.Fatalf("Sentinel LLVM alloc size = %d, want 64", got)
		}
		if got := cgu.Type(sentPhys).Align(); got != 64 {
			t.Fatalf("Sentinel phys align = %d, want 64", got)
		}

		arrPhys, err := m.LowerMemType(arrT)
		if err != nil {
			t.Fatalf("LowerMemType([16]Sentinel): %v", err)
		}
		if got := llvmAllocSize(cgu, arrPhys); got != 1024 {
			t.Fatalf("[16]Sentinel LLVM alloc size = %d, want 1024", got)
		}

		outerPhys, err := m.LowerMemType(outerT)
		if err != nil {
			t.Fatalf("LowerMemType(Outer): %v", err)
		}
		outerPT := cgu.Type(outerPhys)
		if !outerPT.IsPacked() {
			t.Fatalf("Outer containing over-aligned field must be packed so LLVM offset matches 64")
		}
		if got := llvmAllocSize(cgu, outerPhys); got != 128 {
			t.Fatalf("Outer LLVM alloc size = %d, want 128", got)
		}
		physIdx := m.StructPhysFieldIndices(outerT)
		if len(physIdx) != 2 || outerPT.FieldOffset(physIdx[1]) != 64 {
			t.Fatalf("Outer.B phys offset = %d (idx=%v), want 64", outerPT.FieldOffset(physIdx[1]), physIdx)
		}
	})

	t.Run("Wasm32PaddedPtrFieldLayout", func(t *testing.T) {
		spec, err := target.Resolve("wasip1", "wasm", "")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
		pkg := goir.NewPackage("example.com/wasm32ptr", 8, 4)
		u8 := pkg.AddBasicType(goir.TypeUint8)
		ptrT := pkg.AddPointerType(u8)
		byteThenPtr := pkg.AddStructType("example.com/wasm32ptr.BytePtr", []goir.FieldDesc{
			{Name: "A", PkgPath: "example.com/wasm32ptr", TypeID: u8, Offset: 0},
			{Name: "P", PkgPath: "example.com/wasm32ptr", TypeID: ptrT, Offset: 8},
		})
		ptrThenByte := pkg.AddStructType("example.com/wasm32ptr.PtrByte", []goir.FieldDesc{
			{Name: "P", PkgPath: "example.com/wasm32ptr", TypeID: ptrT, Offset: 0},
			{Name: "A", PkgPath: "example.com/wasm32ptr", TypeID: u8, Offset: 8},
		})
		pkg.Freeze()

		cgu := lir.NewCGU("example.com/wasm32ptr", 4)
		m := typelayout.NewMapper(pkg, cgu, spec)

		bpPhys, err := m.LowerMemType(byteThenPtr)
		if err != nil {
			t.Fatalf("LowerMemType(BytePtr): %v", err)
		}
		bpPT := cgu.Type(bpPhys)
		bpIdx := m.StructPhysFieldIndices(byteThenPtr)
		if got := bpPT.FieldOffset(bpIdx[1]); got != 8 {
			t.Fatalf("Wasm32 BytePtr.P offset = %d, want 8", got)
		}
		if got := llvmAllocSize(cgu, bpPhys); got != 16 {
			t.Fatalf("Wasm32 BytePtr LLVM alloc size = %d, want 16", got)
		}

		pbPhys, err := m.LowerMemType(ptrThenByte)
		if err != nil {
			t.Fatalf("LowerMemType(PtrByte): %v", err)
		}
		if got := llvmAllocSize(cgu, pbPhys); got != 16 {
			t.Fatalf("Wasm32 PtrByte LLVM alloc size = %d, want 16", got)
		}
	})
}

func TestLower32BitLLVM64AlignStructPacking(t *testing.T) {
	// Issue #2810: ARM32 and Windows/386 have Go I64Align=4 while LLVM's
	// DataLayout aligns i64/double to 8 bytes. Unpacked { i8, double } or
	// { i32, i64 } would lay out at size 16 with field 1 at offset 8 instead
	// of Go's size 12 and offset 4, overflowing 12-byte stack slots.
	for _, tc := range []struct {
		goos, goarch string
		wantPacked   bool
	}{
		{"linux", "arm", true},
		{"windows", "386", true},
		{"linux", "386", false},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := goir.NewPackage("example.com/s32", 4, 4)
			u8 := pkg.AddBasicType(goir.TypeUint8)
			i32 := pkg.AddBasicType(goir.TypeInt32)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			f64 := pkg.AddBasicType(goir.TypeFloat64)

			// struct { B byte; F float64 }: Go size 12, align 4, F@4.
			bfT := pkg.AddStructType("example.com/s32.BF", []goir.FieldDesc{
				{Name: "B", PkgPath: "example.com/s32", TypeID: u8, Offset: 0},
				{Name: "F", PkgPath: "example.com/s32", TypeID: f64, Offset: 4},
			})
			// struct { A int32; B int64 }: Go size 12, align 4, B@4.
			i32i64T := pkg.AddStructType("example.com/s32.I32I64", []goir.FieldDesc{
				{Name: "A", PkgPath: "example.com/s32", TypeID: i32, Offset: 0},
				{Name: "B", PkgPath: "example.com/s32", TypeID: i64, Offset: 4},
			})
			// struct { A int64; B byte }: Go size 12, align 4, B@8.
			i64bT := pkg.AddStructType("example.com/s32.I64B", []goir.FieldDesc{
				{Name: "A", PkgPath: "example.com/s32", TypeID: i64, Offset: 0},
				{Name: "B", PkgPath: "example.com/s32", TypeID: u8, Offset: 8},
			})
			arrI64bT := pkg.AddArrayType(i64bT, 2)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/s32", 4)
			m := typelayout.NewMapper(pkg, cgu, spec)

			check := func(name string, tid goir.TypeID, wantSize, wantF1Off int64) {
				t.Helper()
				phys, err := m.LowerMemType(tid)
				if err != nil {
					t.Fatalf("LowerMemType(%s): %v", name, err)
				}
				pt := cgu.Type(phys)
				if pt.IsPacked() != tc.wantPacked {
					t.Fatalf("%s: IsPacked=%v, want %v", name, pt.IsPacked(), tc.wantPacked)
				}
				if got := llvmAllocSize(cgu, phys); got != wantSize {
					t.Fatalf("%s: LLVM alloc size=%d, want %d", name, got, wantSize)
				}
				idx := m.StructPhysFieldIndices(tid)
				if len(idx) != 2 || pt.FieldOffset(idx[1]) != wantF1Off {
					t.Fatalf("%s: field 1 offset=%d (idx=%v), want %d", name, pt.FieldOffset(idx[1]), idx, wantF1Off)
				}
			}
			check("BF", bfT, 12, 4)
			check("I32I64", i32i64T, 12, 4)
			check("I64B", i64bT, 12, 8)

			arrPhys, err := m.LowerMemType(arrI64bT)
			if err != nil {
				t.Fatalf("LowerMemType([2]I64B): %v", err)
			}
			if got := llvmAllocSize(cgu, arrPhys); got != 24 {
				t.Fatalf("[2]I64B LLVM alloc size = %d, want 24", got)
			}
		})
	}
}

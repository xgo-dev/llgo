package typelayout

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func rv32Mapper(t *testing.T, spec *target.Spec) (*Mapper, *lir.CGU) {
	t.Helper()
	if spec == nil {
		var err error
		spec, err = target.Resolve("", "", "riscv32-none")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
	}
	word := spec.WordSize()
	pkg := goir.NewPackage("example.com/rv32layout", word, spec.PtrSize())
	cgu := lir.NewCGU("example.com/rv32layout", spec.PtrSize())
	return NewMapper(pkg, cgu, spec), cgu
}

func checkPhysStruct(t *testing.T, name string, m *Mapper, cgu *lir.CGU, goTID goir.TypeID, wantSize, wantAlign int64, wantOffsets []int64, wantPacked bool) lir.PhysType {
	t.Helper()
	ptID, err := m.LowerMemType(goTID)
	if err != nil {
		t.Fatalf("%s LowerMemType: %v", name, err)
	}
	pt := cgu.Type(ptID)
	if pt.Size() != wantSize || pt.Align() != wantAlign || pt.IsPacked() != wantPacked {
		t.Fatalf("%s phys = size %d align %d packed %v, want %d/%d/%v",
			name, pt.Size(), pt.Align(), pt.IsPacked(), wantSize, wantAlign, wantPacked)
	}
	if got := m.llvmAllocSize(pt); got != wantSize {
		t.Fatalf("%s LLVM alloc size = %d, want %d (must match Go size)", name, got, wantSize)
	}
	idx := m.StructPhysFieldIndices(goTID)
	if len(idx) != len(wantOffsets) {
		t.Fatalf("%s phys field map = %v, want %d entries", name, idx, len(wantOffsets))
	}
	for i, want := range wantOffsets {
		if got := pt.FieldOffset(idx[i]); got != want {
			t.Fatalf("%s field %d LLVM offset = %d, want %d (map %v)", name, i, got, want, idx)
		}
	}
	return pt
}

func TestRV32AggregatePhysicalLayoutMatchesGoABI(t *testing.T) {
	m, cgu := rv32Mapper(t, nil)
	pkg := m.Pkg
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	f64 := pkg.AddBasicType(goir.TypeFloat64)
	c128 := pkg.AddBasicType(goir.TypeComplex128)
	ptr := pkg.AddPointerType(u8)
	empty := pkg.AddStructType("Empty", nil)

	if cgu.Type(m.I64T).Align() != 4 || cgu.Type(m.F64T).Align() != 4 {
		t.Fatalf("RV32 scalar align changed: i64=%d f64=%d, want Go ABI 4",
			cgu.Type(m.I64T).Align(), cgu.Type(m.F64T).Align())
	}
	if got := m.llvmNaturalAlign(cgu.Type(m.I64T)); got != 8 {
		t.Fatalf("RV32 i64 LLVM natural align = %d, want 8", got)
	}
	if got := m.llvmNaturalAlign(cgu.Type(m.F64T)); got != 8 {
		t.Fatalf("RV32 f64 LLVM natural align = %d, want 8", got)
	}

	pair := pkg.AddStructType("Pair", []goir.FieldDesc{
		{Name: "P", TypeID: ptr},
		{Name: "N", TypeID: i64},
	})
	pairT := pkg.Type(pair)
	if pairT.Size() != 12 || pairT.Align() != 4 || pairT.Field(0).Offset != 0 || pairT.Field(1).Offset != 4 {
		t.Fatalf("Go Pair layout = size %d align %d offsets %d/%d, want 12/4/0/4",
			pairT.Size(), pairT.Align(), pairT.Field(0).Offset, pairT.Field(1).Offset)
	}
	pairPhys := checkPhysStruct(t, "Pair", m, cgu, pair, 12, 4, []int64{0, 4}, true)
	arrPair := pkg.AddArrayType(pair, 2)
	if got := pkg.Type(arrPair).Size(); got != 24 {
		t.Fatalf("[2]Pair Go size = %d, want 24", got)
	}
	arrPairID, err := m.LowerMemType(arrPair)
	if err != nil {
		t.Fatalf("[2]Pair LowerMemType: %v", err)
	}
	arrPairPT := cgu.Type(arrPairID)
	if arrPairPT.Size() != 24 || m.llvmAllocSize(arrPairPT) != 24 {
		t.Fatalf("[2]Pair phys = size %d llvm alloc %d, want 24", arrPairPT.Size(), m.llvmAllocSize(arrPairPT))
	}
	if elem := arrPairPT.Elem(); elem.ID() != pairPhys.ID() {
		t.Fatalf("[2]Pair element type = %v, want Pair %v", elem.ID(), pairPhys.ID())
	}

	rev := pkg.AddStructType("PairRev", []goir.FieldDesc{
		{Name: "N", TypeID: i64},
		{Name: "P", TypeID: ptr},
	})
	if gt := pkg.Type(rev); gt.Size() != 12 || gt.Field(1).Offset != 8 {
		t.Fatalf("Go PairRev layout = size %d P@%d, want 12/8", gt.Size(), gt.Field(1).Offset)
	}
	checkPhysStruct(t, "PairRev", m, cgu, rev, 12, 4, []int64{0, 8}, true)

	flt := pkg.AddStructType("FloatPair", []goir.FieldDesc{
		{Name: "B", TypeID: u8},
		{Name: "F", TypeID: f64},
	})
	if gt := pkg.Type(flt); gt.Size() != 12 || gt.Field(1).Offset != 4 {
		t.Fatalf("Go FloatPair layout = size %d F@%d, want 12/4", gt.Size(), gt.Field(1).Offset)
	}
	checkPhysStruct(t, "FloatPair", m, cgu, flt, 12, 4, []int64{0, 4}, true)

	cp := pkg.AddStructType("ComplexPair", []goir.FieldDesc{
		{Name: "B", TypeID: u8},
		{Name: "Z", TypeID: c128},
	})
	if gt := pkg.Type(cp); gt.Size() != 20 || gt.Field(1).Offset != 4 {
		t.Fatalf("Go ComplexPair layout = size %d Z@%d, want 20/4", gt.Size(), gt.Field(1).Offset)
	}
	checkPhysStruct(t, "ComplexPair", m, cgu, cp, 20, 4, []int64{0, 4}, true)
	if got := m.llvmAllocSize(cgu.Type(m.Complex128T)); got != 16 {
		t.Fatalf("Complex128 LLVM alloc size = %d, want 16", got)
	}

	nested := pkg.AddStructType("Nested", []goir.FieldDesc{
		{Name: "B", TypeID: u8},
		{Name: "I", TypeID: pair},
	})
	if gt := pkg.Type(nested); gt.Size() != 16 || gt.Field(1).Offset != 4 {
		t.Fatalf("Go Nested layout = size %d I@%d, want 16/4", gt.Size(), gt.Field(1).Offset)
	}
	checkPhysStruct(t, "Nested", m, cgu, nested, 16, 4, []int64{0, 4}, true)

	zero := pkg.AddStructType("Zero", []goir.FieldDesc{
		{Name: "A", TypeID: u8},
		{Name: "Z", TypeID: empty},
		{Name: "N", TypeID: i64},
	})
	if gt := pkg.Type(zero); gt.Size() != 12 || gt.Field(1).Offset != 1 || gt.Field(2).Offset != 4 {
		t.Fatalf("Go Zero layout = size %d Z@%d N@%d, want 12/1/4",
			gt.Size(), gt.Field(1).Offset, gt.Field(2).Offset)
	}
	zeroPT := checkPhysStruct(t, "Zero", m, cgu, zero, 12, 4, []int64{0, 1, 4}, true)
	// Field order in the packed struct: A, Z, [3 x i8], N. The synthetic pad
	// is inserted before N, while the zero-sized Go field remains a real field.
	if zeroPT.NumFields() != 4 || !zeroPT.IsPaddingField(2) || zeroPT.IsPaddingField(1) {
		t.Fatalf("Zero packed fields = %d, pad flags = %v/%v/%v/%v, want 4 and pad at index 2",
			zeroPT.NumFields(), zeroPT.IsPaddingField(0), zeroPT.IsPaddingField(1), zeroPT.IsPaddingField(2), zeroPT.IsPaddingField(3))
	}

	host := pkg.AddHostStructType("HostPair", 16, 8, []goir.FieldDesc{
		{Name: "P", TypeID: ptr, Offset: 0},
		{Name: "N", TypeID: i64, Offset: 8},
	})
	// HostLayout uses the explicit-padding representation so its C-ABI offsets
	// and size stay authoritative even when LLVM's natural layout differs.
	checkPhysStruct(t, "HostPair", m, cgu, host, 16, 8, []int64{0, 8}, true)

	// A non-RV32 target keeps the natural unpacked struct and Go/LLVM agree.
	amd64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	am, acgu := rv32Mapper(t, amd64)
	apkg := am.Pkg
	aPtr := apkg.AddPointerType(apkg.AddBasicType(goir.TypeUint8))
	aI64 := apkg.AddBasicType(goir.TypeInt64)
	aPair := apkg.AddStructType("Pair", []goir.FieldDesc{{Name: "P", TypeID: aPtr}, {Name: "N", TypeID: aI64}})
	if apkg.Type(aPair).Size() != 16 {
		t.Fatalf("amd64 Pair Go size = %d, want 16", apkg.Type(aPair).Size())
	}
	aID, err := am.LowerMemType(aPair)
	if err != nil {
		t.Fatalf("amd64 Pair LowerMemType: %v", err)
	}
	aPT := acgu.Type(aID)
	if aPT.IsPacked() || aPT.Size() != 16 || aPT.Align() != 8 {
		t.Fatalf("amd64 Pair phys = packed=%v size=%d align=%d, want unpacked/16/8",
			aPT.IsPacked(), aPT.Size(), aPT.Align())
	}
}

func TestRV32MapperNilTargetFallbackIsExplicit(t *testing.T) {
	pkg := goir.NewPackage("example.com/niltarget", 4, 4)
	cgu := lir.NewCGU("example.com/niltarget", 4)
	m := NewMapper(pkg, cgu, nil)
	if m.llvmWideAlign != 0 {
		t.Fatalf("nil-target mapper llvmWideAlign = %d, want legacy fallback 0", m.llvmWideAlign)
	}
}

func TestRV32ArrayStrideUsesPhysicalElementLayout(t *testing.T) {
	m, cgu := rv32Mapper(t, nil)
	if got := m.llvmAllocSize(cgu.Type(m.InternArrayType(m.I64T, 2))); got != 16 {
		t.Fatalf("LLVM i64[2] alloc size = %d, want 16", got)
	}
	if got := m.llvmAllocSize(cgu.Type(m.Complex128T)); got != 16 {
		t.Fatalf("LLVM complex128 alloc size = %d, want 16", got)
	}
}

func TestWide64TargetsAggregateLayout(t *testing.T) {
	for _, name := range []string{"riscv32-none", "xtensa", "esp32", "esp32s3"} {
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve("", "", name)
			if err != nil {
				t.Fatalf("target.Resolve(%s): %v", name, err)
			}
			if spec.Info().I64Align != 4 {
				t.Fatalf("%s I64Align = %d, want 4", name, spec.Info().I64Align)
			}
			if !spec.Caps().Has(target.CapRISCV32) && !spec.Caps().Has(target.CapXtensa) {
				t.Fatalf("%s caps = %v, want RV32 or Xtensa", name, spec.Caps())
			}
			m, cgu := rv32Mapper(t, spec)
			if m.llvmWideAlign != 8 || cgu.LLVMWideAlign() != 8 {
				t.Fatalf("%s wide align = mapper %d cgu %d, want 8", name, m.llvmWideAlign, cgu.LLVMWideAlign())
			}
			i64 := cgu.Type(m.I64T)
			f64 := cgu.Type(m.F64T)
			if i64.Align() != 4 || f64.Align() != 4 {
				t.Fatalf("%s LIR scalar align changed: i64=%d f64=%d", name, i64.Align(), f64.Align())
			}
			if i64.LLVMNaturalAlign() != 8 || f64.LLVMNaturalAlign() != 8 ||
				i64.LLVMAllocSize() != 8 || f64.LLVMAllocSize() != 8 {
				t.Fatalf("%s LLVM scalar facts: i64 align/alloc=%d/%d f64=%d/%d",
					name, i64.LLVMNaturalAlign(), i64.LLVMAllocSize(), f64.LLVMNaturalAlign(), f64.LLVMAllocSize())
			}
			pkg := m.Pkg
			ptr := pkg.AddPointerType(pkg.AddBasicType(goir.TypeUint8))
			ki64 := pkg.AddBasicType(goir.TypeInt64)
			pair := pkg.AddStructType("Pair", []goir.FieldDesc{{Name: "P", TypeID: ptr}, {Name: "N", TypeID: ki64}})
			checkPhysStruct(t, name+" Pair", m, cgu, pair, 12, 4, []int64{0, 4}, true)
			c128 := cgu.Type(m.Complex128T)
			if c128.Size() != 16 || c128.Align() != 4 || !c128.IsPacked() ||
				c128.LLVMAllocSize() != 16 || c128.FieldOffset(0) != 0 || c128.FieldOffset(1) != 8 {
				t.Fatalf("%s Complex128T = size %d align %d packed %v alloc %d offs %d/%d, want 16/4/true/16/0/8",
					name, c128.Size(), c128.Align(), c128.IsPacked(), c128.LLVMAllocSize(),
					c128.FieldOffset(0), c128.FieldOffset(1))
			}
		})
	}
}

func TestWide64PlanResultLayoutTuples(t *testing.T) {
	for _, name := range []string{"riscv32-none", "esp32s3"} {
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve("", "", name)
			if err != nil {
				t.Fatal(err)
			}
			m, cgu := rv32Mapper(t, spec)
			pkg := m.Pkg
			i32 := pkg.Type(pkg.AddBasicType(goir.TypeInt32))
			i64 := pkg.Type(pkg.AddBasicType(goir.TypeInt64))
			bl := pkg.Type(pkg.AddBasicType(goir.TypeBool))
			for _, tc := range []struct {
				name    string
				res     []goir.Type
				size    int64
				offsets []int64
				alloc   int64
			}{
				{"i32_i64", []goir.Type{i32, i64}, 12, []int64{0, 4}, 12},
				{"i64_i64", []goir.Type{i64, i64}, 16, []int64{0, 8}, 16},
				{"i64_bool", []goir.Type{i64, bl}, 12, []int64{0, 8}, 12},
				// bool before int64 forces an internal padding field, so the
				// logical result index 1 maps to physical field index 2.
				{"bool_i64", []goir.Type{bl, i64}, 12, []int64{0, 4}, 12},
			} {
				rl, err := m.PlanResultLayout(tc.res)
				if err != nil {
					t.Fatalf("%s %s: %v", name, tc.name, err)
				}
				if rl.HasSRet {
					t.Fatalf("%s %s: unexpected sret", name, tc.name)
				}
				pt := cgu.Type(rl.MultiRetStruct)
				if !pt.IsPacked() || pt.Size() != tc.size || pt.Align() != 4 {
					t.Fatalf("%s %s tuple = packed %v size %d align %d, want true/%d/4",
						name, tc.name, pt.IsPacked(), pt.Size(), pt.Align(), tc.size)
				}
				if pt.LLVMAllocSize() != tc.alloc {
					t.Fatalf("%s %s LLVMAllocSize = %d, want %d", name, tc.name, pt.LLVMAllocSize(), tc.alloc)
				}
				for i, want := range tc.offsets {
					phys := rl.ResultFieldIndex(i)
					if phys < 0 || phys >= int(pt.NumFields()) || pt.IsPaddingField(phys) {
						t.Fatalf("%s %s result %d maps to invalid physical field %d", name, tc.name, i, phys)
					}
					if !pt.IsPacked() {
						t.Fatalf("%s %s result field %d is expected in packed tuple", name, tc.name, i)
					}
					if got := pt.FieldOffset(phys); got != want {
						t.Fatalf("%s %s real field %d offset = %d (phys %d), want %d",
							name, tc.name, i, got, phys, want)
					}
				}
				if tc.name == "bool_i64" && rl.ResultFieldIndex(1) != 2 {
					t.Fatalf("%s bool_i64 result 1 physical index = %d, want 2", name, rl.ResultFieldIndex(1))
				}
			}
		})
	}
}

func TestWide64ArraysAndLargeAggregates(t *testing.T) {
	for _, name := range []string{"riscv32-none", "esp32s3"} {
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve("", "", name)
			if err != nil {
				t.Fatal(err)
			}
			m, cgu := rv32Mapper(t, spec)
			pkg := m.Pkg
			u8 := pkg.AddBasicType(goir.TypeUint8)
			f64 := pkg.AddBasicType(goir.TypeFloat64)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			c128 := pkg.AddBasicType(goir.TypeComplex128)
			ptr := pkg.AddPointerType(u8)
			pair := pkg.AddStructType("Pair", []goir.FieldDesc{{Name: "P", TypeID: ptr}, {Name: "N", TypeID: i64}})

			// [N]f64 and [N]complex128 inside a struct at Go offset 4.
			sF := pkg.AddStructType("ByteF64s", []goir.FieldDesc{
				{Name: "B", TypeID: u8},
				{Name: "A", TypeID: pkg.AddArrayType(f64, 2)},
			})
			if gt := pkg.Type(sF); gt.Size() != 20 || gt.Field(1).Offset != 4 {
				t.Fatalf("%s ByteF64s Go layout = %d/%d, want 20/4", name, gt.Size(), gt.Field(1).Offset)
			}
			checkPhysStruct(t, name+" ByteF64s", m, cgu, sF, 20, 4, []int64{0, 4}, true)

			sZ := pkg.AddStructType("ByteC128s", []goir.FieldDesc{
				{Name: "B", TypeID: u8},
				{Name: "A", TypeID: pkg.AddArrayType(c128, 2)},
			})
			if gt := pkg.Type(sZ); gt.Size() != 36 || gt.Field(1).Offset != 4 {
				t.Fatalf("%s ByteC128s Go layout = %d/%d, want 36/4", name, gt.Size(), gt.Field(1).Offset)
			}
			checkPhysStruct(t, name+" ByteC128s", m, cgu, sZ, 36, 4, []int64{0, 4}, true)

			// [N]struct (the inner struct itself is packed on wide64 targets).
			sP := pkg.AddStructType("BytePairs", []goir.FieldDesc{
				{Name: "B", TypeID: u8},
				{Name: "A", TypeID: pkg.AddArrayType(pair, 2)},
			})
			if gt := pkg.Type(sP); gt.Size() != 28 || gt.Field(1).Offset != 4 {
				t.Fatalf("%s BytePairs Go layout = %d/%d, want 28/4", name, gt.Size(), gt.Field(1).Offset)
			}
			checkPhysStruct(t, name+" BytePairs", m, cgu, sP, 28, 4, []int64{0, 4}, true)

			// Large aggregate (>64 B) through ParamByVal and SRet.
			big := pkg.AddStructType("Big", []goir.FieldDesc{
				{Name: "B", TypeID: u8},
				{Name: "A", TypeID: pkg.AddArrayType(i64, 8)},
			})
			if gt := pkg.Type(big); gt.Size() != 68 || gt.Field(1).Offset != 4 {
				t.Fatalf("%s Big Go layout = %d/%d, want 68/4", name, gt.Size(), gt.Field(1).Offset)
			}
			bigPTID, err := m.LowerMemType(big)
			if err != nil {
				t.Fatal(err)
			}
			bigPT := cgu.Type(bigPTID)
			if !bigPT.IsPacked() || bigPT.Size() != 68 || bigPT.Align() != 4 || bigPT.LLVMAllocSize() != 68 {
				t.Fatalf("%s Big phys = packed %v size %d align %d alloc %d, want true/68/4/68",
					name, bigPT.IsPacked(), bigPT.Size(), bigPT.Align(), bigPT.LLVMAllocSize())
			}
			ps, byVal, err := m.ParamSpecFor(pkg.Type(big))
			if err != nil {
				t.Fatal(err)
			}
			if !byVal || ps.Attr != lir.ParamByVal || ps.ByValSize != 68 || ps.LogicalType != bigPTID {
				t.Fatalf("%s Big ParamSpec = byVal %v attr %v size %d logical %d, want true/ByVal/68/%d",
					name, byVal, ps.Attr, ps.ByValSize, ps.LogicalType, bigPTID)
			}
			rl, err := m.PlanResultLayout([]goir.Type{pkg.Type(big)})
			if err != nil {
				t.Fatal(err)
			}
			if !rl.HasSRet || rl.SRetSize != 68 || rl.SRetAlign != 4 || rl.SRetSpec.ByValSize != 68 {
				t.Fatalf("%s Big sret = has %v size %d align %d spec %d, want true/68/4/68",
					name, rl.HasSRet, rl.SRetSize, rl.SRetAlign, rl.SRetSpec.ByValSize)
			}
		})
	}
}

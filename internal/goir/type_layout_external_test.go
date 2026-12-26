package goir_test

import (
	"crypto/sha256"
	gotypes "go/types"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

// TestHostLayoutStructPreservesTargetABI verifies Windows/386 C ABI HostLayout
// preservation (Size=32, Align=8, float64@8) and ordinary Go embedding/padding.
func TestHostLayoutStructPreservesTargetABI(t *testing.T) {
	pkg := goir.NewPackage("example.com/host", 4, 4)
	markerT := pkg.AddStructType("structs.HostLayout", nil)
	byteT := pkg.AddBasicType(goir.TypeUint8)
	f64T := pkg.AddBasicType(goir.TypeFloat64)
	ptrByteT := pkg.AddPointerType(byteT)
	uptrT := pkg.AddBasicType(goir.TypeUintptr)
	emptyS := pkg.AddStructType("", nil)

	wantOffsets := []int64{0, 0, 8, 16, 20, 24}
	recordFields := []goir.FieldDesc{
		{Name: "_", TypeID: markerT, Offset: 0},
		{Name: "B", TypeID: byteT, Offset: 0},
		{Name: "F", TypeID: f64T, Offset: 8},
		{Name: "P", TypeID: ptrByteT, Offset: 16},
		{Name: "U", TypeID: uptrT, Offset: 20},
		{Name: "Tail", TypeID: byteT, Offset: 24},
	}

	ordID := pkg.AddStructType("example.com/host.OrdinaryRecord", recordFields)
	if ordT := pkg.Type(ordID); ordT.HasHostLayout() || ordT.Size() != 24 || ordT.Align() != 4 || ordT.Field(2).Offset != 4 {
		t.Fatalf("ordinary 386 struct mismatch: host=%v size=%d align=%d F@%d",
			ordT.HasHostLayout(), ordT.Size(), ordT.Align(), ordT.Field(2).Offset)
	}

	hostID := pkg.AddHostStructType("example.com/host.Record", 32, 8, recordFields)
	hostT := pkg.Type(hostID)
	if !hostT.HasHostLayout() || hostT.Size() != 32 || hostT.Align() != 8 || !hostT.HasPointers() {
		t.Fatalf("HostLayout Record mismatch: host=%v size=%d align=%d ptrs=%v",
			hostT.HasHostLayout(), hostT.Size(), hostT.Align(), hostT.HasPointers())
	}
	for i, wantOff := range wantOffsets {
		if gotOff := hostT.Field(i).Offset; gotOff != wantOff {
			t.Fatalf("HostLayout Record field %d offset = %d, want %d", i, gotOff, wantOff)
		}
	}

	outerID := pkg.AddStructType("example.com/host.Outer", []goir.FieldDesc{
		{Name: "B", TypeID: byteT},
		{Name: "Value", TypeID: hostID},
		{Name: "Tail", TypeID: byteT},
	})
	if outerT := pkg.Type(outerID); outerT.Size() != 48 || outerT.Align() != 8 || outerT.Field(1).Offset != 8 || outerT.Field(2).Offset != 40 {
		t.Fatalf("Outer{B, Record, Tail} mismatch: size=%d align=%d", outerT.Size(), outerT.Align())
	}

	goTailID := pkg.AddStructType("example.com/host.GoTail", []goir.FieldDesc{
		{Name: "Value", TypeID: hostID},
		{Name: "Tail", TypeID: emptyS},
	})
	if goTailT := pkg.Type(goTailID); goTailT.Size() != 40 || goTailT.Align() != 8 || goTailT.Field(1).Offset != 32 {
		t.Fatalf("GoTail mismatch: size=%d align=%d", goTailT.Size(), goTailT.Align())
	}

	if arr2 := pkg.Type(pkg.AddArrayType(hostID, 2)); arr2.Size() != 64 || arr2.Align() != 8 {
		t.Fatalf("[2]Record mismatch: size=%d align=%d", arr2.Size(), arr2.Align())
	}

	fwdID := pkg.DeclareNamedType("example.com/host.FwdRecord")
	fwdHandle := pkg.Type(fwdID)
	pkg.CompleteHostStructType(fwdID, 32, 8, recordFields)
	if !fwdHandle.IsComplete() || !fwdHandle.HasHostLayout() || fwdHandle.Size() != 32 || fwdHandle.Align() != 8 || fwdHandle.Field(2).Offset != 8 {
		t.Fatalf("CompleteHostStructType mismatch")
	}

	// Malformed HostLayout specs (bad align, indivisible size, overlapping/overflowing field) panic.
	assertPanics(t, "non-power-of-two align", func() {
		_ = pkg.AddHostStructType("bad.Align", 12, 3, nil)
	})
	assertPanics(t, "size not multiple of align", func() {
		_ = pkg.AddHostStructType("bad.Size", 30, 8, recordFields)
	})
	assertPanics(t, "overlapping host fields", func() {
		_ = pkg.AddHostStructType("bad.Overlap", 16, 8, []goir.FieldDesc{
			{Name: "F1", TypeID: f64T, Offset: 0},
			{Name: "F2", TypeID: f64T, Offset: 4},
		})
	})
	assertPanics(t, "field exceeds host struct size", func() {
		_ = pkg.AddHostStructType("bad.Bounds", 8, 8, []goir.FieldDesc{
			{Name: "F1", TypeID: f64T, Offset: 4},
		})
	})
	pkg.Freeze()
}

// TestStructLayoutMatchesGoTypesSizes cross-checks GoIR struct sizes, alignments,
// and field offsets against go/types.SizesFor on arm64 (LP64) and 386 (ILP32).
func TestStructLayoutMatchesGoTypesSizes(t *testing.T) {
	emptyGoStruct := gotypes.NewStruct(nil, nil)
	int8Go := gotypes.Typ[gotypes.Int8]
	int32Go := gotypes.Typ[gotypes.Int32]
	int64Go := gotypes.Typ[gotypes.Int64]

	for _, arch := range []struct {
		goarch   string
		wordSize int64
		addrSize int64
	}{{"arm64", 8, 8}, {"386", 4, 4}} {
		t.Run(arch.goarch, func(t *testing.T) {
			goSizes := gotypes.SizesFor("gc", arch.goarch)
			pkg := goir.NewPackage("example.com/layout", arch.wordSize, arch.addrSize)
			i8 := pkg.AddBasicType(goir.TypeInt8)
			i32 := pkg.AddBasicType(goir.TypeInt32)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			emptyS := pkg.AddStructType("", nil)
			arr0I64 := pkg.AddArrayType(i64, 0)
			arr7Byte := pkg.AddArrayType(i8, 7)
			arr8Byte := pkg.AddArrayType(i8, 8)

			cases := []struct {
				name       string
				goFields   []*gotypes.Var
				goirFields []goir.FieldDesc
			}{
				{"empty", nil, nil},
				{
					"int32_trailing_zero_struct",
					[]*gotypes.Var{gotypes.NewField(0, nil, "I", int32Go, false), gotypes.NewField(0, nil, "Z", emptyGoStruct, false)},
					[]goir.FieldDesc{{Name: "I", TypeID: i32}, {Name: "Z", TypeID: emptyS}},
				},
				{
					"int32_trailing_zero_len_int64_array",
					[]*gotypes.Var{gotypes.NewField(0, nil, "I", int32Go, false), gotypes.NewField(0, nil, "A", gotypes.NewArray(int64Go, 0), false)},
					[]goir.FieldDesc{{Name: "I", TypeID: i32}, {Name: "A", TypeID: arr0I64}},
				},
				{
					"leading_zero_struct_int32",
					[]*gotypes.Var{gotypes.NewField(0, nil, "Z", emptyGoStruct, false), gotypes.NewField(0, nil, "I", int32Go, false)},
					[]goir.FieldDesc{{Name: "Z", TypeID: emptyS}, {Name: "I", TypeID: i32}},
				},
				{
					"int8_trailing_zero_struct",
					[]*gotypes.Var{gotypes.NewField(0, nil, "B", int8Go, false), gotypes.NewField(0, nil, "Z", emptyGoStruct, false)},
					[]goir.FieldDesc{{Name: "B", TypeID: i8}, {Name: "Z", TypeID: emptyS}},
				},
				{
					"int64_arr7_trailing_zero_struct",
					[]*gotypes.Var{gotypes.NewField(0, nil, "A", int64Go, false), gotypes.NewField(0, nil, "B", gotypes.NewArray(int8Go, 7), false), gotypes.NewField(0, nil, "Z", emptyGoStruct, false)},
					[]goir.FieldDesc{{Name: "A", TypeID: i64}, {Name: "B", TypeID: arr7Byte}, {Name: "Z", TypeID: emptyS}},
				},
				{
					"int64_arr8_trailing_zero_struct",
					[]*gotypes.Var{gotypes.NewField(0, nil, "A", int64Go, false), gotypes.NewField(0, nil, "B", gotypes.NewArray(int8Go, 8), false), gotypes.NewField(0, nil, "Z", emptyGoStruct, false)},
					[]goir.FieldDesc{{Name: "A", TypeID: i64}, {Name: "B", TypeID: arr8Byte}, {Name: "Z", TypeID: emptyS}},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					goSt := gotypes.NewStruct(tc.goFields, nil)
					wantSize := goSizes.Sizeof(goSt)
					wantAlign := goSizes.Alignof(goSt)
					wantOffsets := goSizes.Offsetsof(tc.goFields)

					id := pkg.AddStructType("", tc.goirFields)
					gt := pkg.Type(id)
					if gt.Size() != wantSize || gt.Align() != wantAlign {
						t.Fatalf("GoIR size=%d align=%d, want go/types(%s) size=%d align=%d",
							gt.Size(), gt.Align(), arch.goarch, wantSize, wantAlign)
					}
					for i, wantOff := range wantOffsets {
						if gotOff := gt.Field(i).Offset; gotOff != wantOff {
							t.Fatalf("field %d offset = %d, want %d", i, gotOff, wantOff)
						}
					}
					arrID := pkg.AddArrayType(id, 2)
					if gotArrSize, wantArrSize := pkg.Type(arrID).Size(), goSizes.Sizeof(gotypes.NewArray(goSt, 2)); gotArrSize != wantArrSize {
						t.Fatalf("[2]S array size = %d, want %d", gotArrSize, wantArrSize)
					}
				})
			}
		})
	}
}

// TestGoIdentifierPackageIdentityMatchesGoTypes compares GoIR struct-field and
// interface-method equality against go/types.Identical across packages a and b.
func TestGoIdentifierPackageIdentityMatchesGoTypes(t *testing.T) {
	goPkgA := gotypes.NewPackage("example.com/a", "a")
	goPkgB := gotypes.NewPackage("example.com/b", "b")
	goEmptySig := gotypes.NewSignatureType(nil, nil, nil, nil, nil, false)

	pkgA := goir.NewPackage("example.com/a", 8, 8)
	pkgB := goir.NewPackage("example.com/b", 8, 8)
	aI32 := pkgA.AddBasicType(goir.TypeInt32)
	bI32 := pkgB.AddBasicType(goir.TypeInt32)
	aSig := pkgA.AddFuncType(nil, nil, directive.CallConvGo, false)
	bSig := pkgB.AddFuncType(nil, nil, directive.CallConvGo, false)

	goStructPrivA := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgA, "x", gotypes.Typ[gotypes.Int32], false)}, nil)
	goStructPrivB := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgB, "x", gotypes.Typ[gotypes.Int32], false)}, nil)
	irStructPrivA := pkgA.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: aI32}})
	irStructPrivB := pkgB.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: bI32}})
	if want, got := gotypes.Identical(goStructPrivA, goStructPrivB), pkgA.Type(irStructPrivA).Identical(pkgB.Type(irStructPrivB)); got != want || got {
		t.Fatalf("unexported struct{x int32} across a/b: got=%v want=%v", got, want)
	}

	goStructExpA := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgA, "X", gotypes.Typ[gotypes.Int32], false)}, nil)
	goStructExpB := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgB, "X", gotypes.Typ[gotypes.Int32], false)}, nil)
	irStructExpA := pkgA.AddStructType("", []goir.FieldDesc{{Name: "X", PkgPath: "example.com/a", TypeID: aI32}})
	irStructExpB := pkgB.AddStructType("", []goir.FieldDesc{{Name: "X", PkgPath: "example.com/b", TypeID: bI32}})
	if want, got := gotypes.Identical(goStructExpA, goStructExpB), pkgA.Type(irStructExpA).Identical(pkgB.Type(irStructExpB)); got != want || !got {
		t.Fatalf("exported struct{X int32} across a/b: got=%v want=%v", got, want)
	}

	goIfaceExpA := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgA, "Read", goEmptySig)}, nil).Complete()
	goIfaceExpB := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgB, "Read", goEmptySig)}, nil).Complete()
	irIfaceExpA := pkgA.AddInterfaceType("", []goir.MethodDesc{{Name: "Read", PkgPath: "example.com/a", SigID: aSig}})
	irIfaceExpB := pkgB.AddInterfaceType("", []goir.MethodDesc{{Name: "Read", PkgPath: "example.com/b", SigID: bSig}})
	if want, got := gotypes.Identical(goIfaceExpA, goIfaceExpB), pkgA.Type(irIfaceExpA).Identical(pkgB.Type(irIfaceExpB)); got != want || !got {
		t.Fatalf("exported interface{Read()} across a/b: got=%v want=%v", got, want)
	}

	goIfacePrivA := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgA, "read", goEmptySig)}, nil).Complete()
	goIfacePrivB := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgB, "read", goEmptySig)}, nil).Complete()
	irIfacePrivA := pkgA.AddInterfaceType("", []goir.MethodDesc{{Name: "read", SigID: aSig}})
	irIfacePrivB := pkgB.AddInterfaceType("", []goir.MethodDesc{{Name: "read", SigID: bSig}})
	if want, got := gotypes.Identical(goIfacePrivA, goIfacePrivB), pkgA.Type(irIfacePrivA).Identical(pkgB.Type(irIfacePrivB)); got != want || got {
		t.Fatalf("unexported interface{read()} across a/b: got=%v want=%v", got, want)
	}

	goStructBlankA := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgA, "_", gotypes.Typ[gotypes.Int32], false)}, nil)
	goStructBlankB := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgB, "_", gotypes.Typ[gotypes.Int32], false)}, nil)
	irStructBlankA := pkgA.AddStructType("", []goir.FieldDesc{{Name: "_", TypeID: aI32}})
	irStructBlankB := pkgB.AddStructType("", []goir.FieldDesc{{Name: "_", TypeID: bI32}})
	if want, got := gotypes.Identical(goStructBlankA, goStructBlankB), pkgA.Type(irStructBlankA).Identical(pkgB.Type(irStructBlankB)); got != want || got {
		t.Fatalf("blank struct{_ int32} across a/b: got=%v want=%v", got, want)
	}

	irStructPrivA2 := pkgA.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: aI32}})
	if !pkgA.Type(irStructPrivA).Identical(pkgA.Type(irStructPrivA2)) {
		t.Fatal("same-package struct{x int32} must compare equal")
	}
	irIfacePrivA2 := pkgA.AddInterfaceType("", []goir.MethodDesc{{Name: "read", PkgPath: "example.com/a", SigID: aSig}})
	if !pkgA.Type(irIfacePrivA).Identical(pkgA.Type(irIfacePrivA2)) {
		t.Fatal("same-package interface{read()} must compare equal")
	}
}

func TestForwardDeclaredAndRecursiveTypesAndFMVPolicy(t *testing.T) {
	// 1. Forward-declared Type handle survives arena reallocations.
	pkg := goir.NewPackage("example.com/grow", 8, 8)
	recurID := pkg.DeclareNamedType("example.com/grow.Recur")
	savedHandle := pkg.Type(recurID)
	if savedHandle.IsComplete() {
		t.Fatal("forward-declared Type must initially report IsComplete() == false")
	}
	for range 128 {
		_ = pkg.AddBasicType(goir.TypeInt64)
	}
	pkg.CompleteFuncType(recurID, []goir.TypeID{recurID}, nil, directive.CallConvGo, false)
	pkg.Freeze()
	freshHandle := pkg.Type(recurID)
	if !savedHandle.IsComplete() || !freshHandle.IsComplete() || !savedHandle.Identical(freshHandle) {
		t.Fatal("savedHandle became stale after arena growth")
	}

	// 2. Recursive `type Recur func(Recur)` equality across packages & interface rejection.
	other := goir.NewPackage("example.com/grow", 8, 8)
	otherRecur := other.DeclareNamedType("example.com/grow.Recur")
	other.CompleteFuncType(otherRecur, []goir.TypeID{otherRecur}, nil, directive.CallConvGo, false)
	if !pkg.Type(recurID).Identical(other.Type(otherRecur)) {
		t.Fatal("identical recursive `type Recur func(Recur)` across packages must compare equal")
	}
	ipkg := goir.NewPackage("example.com/iface", 8, 8)
	mSig := ipkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceA := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "A", SigID: mSig}})
	ifaceB := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "B", SigID: mSig}})
	if ipkg.Type(ifaceA).Identical(ipkg.Type(ifaceB)) {
		t.Fatal("interface{ A() } must NOT equal interface{ B() }")
	}

	// 3. FMV CloneVariantInto configures internal policy while preserving source.
	src := goir.NewPackage("example.com/simd", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	sig := src.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := src.NewFuncBuilder("example.com/simd.Dot", sig)
	fb.SetPolicy(goir.PolicyExported | goir.PolicyNoEscape)
	orig := src.AddFunc(fb)

	dst := src.Derive()
	avx2 := dst.AddFunc(orig.CloneVariantInto(dst, "example.com/simd.Dot$avx2", goir.CloneVariantOpts{
		SetPolicy:      goir.PolicyNoInline,
		TargetFeatures: "+avx2",
	}))
	if avx2.IsExported() || !avx2.IsNoInline() || avx2.TargetFeatures() != "+avx2" || avx2.Policy()&goir.PolicyNoEscape == 0 {
		t.Fatalf("unexpected avx2 FMV variant: exported=%v noinline=%v features=%q", avx2.IsExported(), avx2.IsNoInline(), avx2.TargetFeatures())
	}
	if !orig.IsExported() || orig.IsNoInline() || orig.TargetFeatures() != "" {
		t.Fatal("orig policy/features mutated")
	}
}

func TestSummaryDeepIsolationAndReadOnlyPkgPath(t *testing.T) {
	src := goir.NewPackage("example.com/user", 8, 8)
	if src.PkgPath() != "example.com/user" || src.Policy().SuppressLoopPreempt() {
		t.Fatalf("unexpected PkgPath/Policy: path=%q", src.PkgPath())
	}
	if !goir.NewPackage("runtime", 8, 8).Policy().SuppressLoopPreempt() {
		t.Fatal("runtime package must report SuppressLoopPreempt() == true")
	}

	var e0 goir.EmbedBlob
	e0.Sym = "example.com/user.asset"
	oldEmbed := []byte{9, 8, 7}
	e0.SetData(oldEmbed)
	src.AddEmbed(e0)

	input := &goir.RawSummary{
		PkgPath: "example.com/user",
		Funcs: []goir.FuncSummary{{
			Sym:            "example.com/user.Run",
			DirectCalls:    []string{"example.com/dep.A"},
			IfaceCallSlots: []string{"io.Reader.Read#0"},
		}},
		BoxedImpls: []goir.IfaceImpl{{SlotKey: "io.Reader.Read#0", ConcreteMethod: "(*example.com/user.R).Read"}},
	}
	src.SetSummary(input)
	dst := src.Derive()

	input.PkgPath = "mutated"
	input.Funcs[0].DirectCalls[0] = "evil.Call"
	input.BoxedImpls[0].SlotKey = "evil.Impl"

	dstSum := dst.Summary()
	dstSum.Funcs[0].DirectCalls[0] = "dst.Mutated"
	dstSum.BoxedImpls[0].ConcreteMethod = "dst.Mutated"

	for name, p := range map[string]*goir.Package{"src": src, "dst": dst} {
		got := p.Summary()
		fs, ok := got.Func("example.com/user.Run")
		if !ok || got.PkgPath != "example.com/user" || fs.DirectCalls[0] != "example.com/dep.A" || got.BoxedImpls[0].SlotKey != "io.Reader.Read#0" {
			t.Fatalf("%s summary corrupted: %+v", name, got)
		}
	}

	newEmbed := []byte{77, 78, 79, 80}
	ed := dst.Embed(0)
	ed.SetData(newEmbed)
	dst.SetEmbed(0, ed)
	if src.Embed(0).SHA256() != sha256.Sum256(oldEmbed) || dst.Embed(0).SHA256() != sha256.Sum256(newEmbed) {
		t.Fatal("EmbedBlob SHA256 isolation failed")
	}
	dst.Freeze()

	var wg sync.WaitGroup
	wantDigest := sha256.Sum256(newEmbed)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			child := dst.Derive()
			if child.Embed(0).SHA256() != wantDigest || child.Embed(0).DataByte(0) != 77 {
				t.Errorf("concurrent frozen EmbedBlob read mismatch")
			}
		}()
	}
	wg.Wait()
}

// TestTypeConstructorsPopulateLayoutAndGCMetadata verifies target layouts across ILP32/W32/LP64.
func TestTypeConstructorsPopulateLayoutAndGCMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wordSize int64
		addrSize int64
		strSize  int64
		goFnSize int64
		cFnSize  int64
		i64Align int64
	}{
		{"ilp32", 4, 4, 8, 4, 4, 4},
		{"wasm32_w32_j32", 8, 4, 16, 8, 4, 8},
		{"lp64_j64", 8, 8, 16, 8, 8, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/abi", tc.wordSize, tc.addrSize)
			strID := pkg.AddBasicType(goir.TypeString)
			uptrID := pkg.AddBasicType(goir.TypeUnsafePtr)
			uintptrID := pkg.AddBasicType(goir.TypeUintptr)
			i64ID := pkg.AddBasicType(goir.TypeInt64)
			goFnID := pkg.AddFuncType([]goir.TypeID{strID}, []goir.TypeID{uptrID}, directive.CallConvGo, false)
			cFnID := pkg.AddFuncType([]goir.TypeID{uintptrID}, nil, directive.CallConvCdecl, false)

			if strT := pkg.Type(strID); !strT.HasPointers() || strT.Size() != tc.strSize || strT.Align() != tc.wordSize {
				t.Fatalf("TypeString mismatch: %+v", strT)
			}
			if uptrT := pkg.Type(uptrID); !uptrT.HasPointers() || uptrT.Size() != tc.wordSize {
				t.Fatalf("TypeUnsafePtr mismatch")
			}
			if uintptrT := pkg.Type(uintptrID); uintptrT.HasPointers() || uintptrT.Size() != tc.wordSize {
				t.Fatalf("TypeUintptr mismatch")
			}
			if i64T := pkg.Type(i64ID); i64T.HasPointers() || i64T.Size() != 8 || i64T.Align() != tc.i64Align {
				t.Fatalf("TypeInt64 mismatch")
			}
			if goFnT := pkg.Type(goFnID); !goFnT.HasPointers() || goFnT.Size() != tc.goFnSize || goFnT.IsNativeFunc() {
				t.Fatalf("CallConvGo TypeFunc mismatch")
			}
			if cFnT := pkg.Type(cFnID); cFnT.HasPointers() || cFnT.Size() != tc.cFnSize || !cFnT.IsNativeFunc() {
				t.Fatalf("CallConvCdecl TypeFunc mismatch")
			}
		})
	}
}

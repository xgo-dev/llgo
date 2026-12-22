package goir_test

import (
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func assertPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic, did not panic", name)
		}
	}()
	fn()
}

// TestExternalDeriveRetainsCallsAndEnforcesImmutability verifies from outside
// package goir that:
//  1. Registered Func/Block/Value/Type handles are immutable value handles so
//     neither field writes nor whole-struct assignment (*(&f) = other) can
//     overwrite a Package's registered function or type tables.
//  2. Deriving dst auto-freezes src (rejecting subsequent mutations on src while
//     supporting concurrent Derive() calls under -race), retains untouched
//     callers (Run) with live OpCall references resolving seamlessly to replaced
//     callees (F) in dst, and seals FuncBuilders once committed.
//  3. Global and EmbedBlob payloads cannot alias writes back to src, and
//     EmbedBlob.SetData updates SHA256() during single-owner construction while
//     frozen EmbedBlobs support race-free concurrent reads.
func TestExternalDeriveRetainsCallsAndEnforcesImmutability(t *testing.T) {
	src := goir.NewPackage("example.com/demo", 8, 8)
	voidT := src.AddBasicType(goir.TypeVoid)
	i32 := src.AddBasicType(goir.TypeInt32)
	i64 := src.AddBasicType(goir.TypeInt64)
	origSig := src.AddFuncType([]goir.TypeID{i32}, []goir.TypeID{i32}, directive.CallConvGo, false)
	runSig := src.AddFuncType(nil, nil, directive.CallConvGo, false)
	symF := src.AddSymbol("example.com/demo.F")

	fBuilder := src.NewFuncBuilder("example.com/demo.F", origSig)
	fBuilder.SetPolicy(goir.PolicyExported)
	origF := src.AddFunc(fBuilder)
	// Committing seals fBuilder against further edits or double commits.
	assertPanics(t, "mutate committed FuncBuilder", func() { fBuilder.SetPolicy(0) })
	assertPanics(t, "double AddFunc committed FuncBuilder", func() { src.AddFunc(fBuilder) })

	runBuilder := src.NewFuncBuilder("example.com/demo.Run", runSig)
	entryBlk := runBuilder.AddBlock()
	callID := runBuilder.AddCall(entryBlk, ssa.NoValue, symF, voidT)
	origRun := src.AddFunc(runBuilder)

	assertPanics(t, "AddFunc(nil)", func() { src.AddFunc(nil) })
	assertPanics(t, "ReplaceFunc(nil)", func() { src.ReplaceFunc(nil) })

	var g0 goir.Global
	g0.Sym = "example.com/demo.buf"
	g0.SetData([]byte{1, 2, 3})
	src.AddGlobal(g0)

	var e0 goir.EmbedBlob
	e0.Sym = "example.com/demo.asset"
	oldEmbed := []byte{9, 8, 7}
	e0.SetData(oldEmbed)
	if got, want := e0.SHA256(), sha256.Sum256(oldEmbed); got != want {
		t.Fatalf("initial EmbedBlob.SHA256() = %x, want %x", got, want)
	}
	var zeroBlob goir.EmbedBlob
	if got, want := zeroBlob.SHA256(), sha256.Sum256(nil); got != want {
		t.Fatalf("zero EmbedBlob.SHA256() = %x, want %x", got, want)
	}
	src.AddEmbed(e0)

	// Reassigning a local Func handle value (or pointer to it) cannot overwrite src's table.
	localF := src.Func("example.com/demo.F")
	fPtr := &localF
	*fPtr = src.Func("example.com/demo.Run")
	if src.Func("example.com/demo.F").Sym() != "example.com/demo.F" || src.FuncAt(0).Sym() != "example.com/demo.F" {
		t.Fatal("overwriting local Func handle mutated src function table")
	}

	// Derive automatically freezes src so parent mutations are rejected immediately.
	dst := src.Derive()
	if !src.IsFrozen() || dst.IsFrozen() {
		t.Fatalf("unexpected freeze states: src=%v dst=%v", src.IsFrozen(), dst.IsFrozen())
	}
	assertPanics(t, "mutate frozen src AddBasicType", func() { _ = src.AddBasicType(goir.TypeBool) })
	assertPanics(t, "mutate frozen src NewFunc", func() { _ = src.NewFunc("example.com/demo.Late", runSig) })
	assertPanics(t, "mutate frozen src AddSymbol", func() { _ = src.AddSymbol("late") })
	assertPanics(t, "mutate frozen src AddGlobal", func() { _ = src.AddGlobal(g0) })
	assertPanics(t, "mutate frozen src SetEmbed", func() { src.SetEmbed(0, e0) })

	// Allocate a new signature ONLY in dst so its TypeID is out of range for src.
	dstOnlySig := dst.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	if int(dstOnlySig) < src.NumTypes() {
		t.Fatalf("dstOnlySig (%d) must not exist in src (NumTypes=%d)", dstOnlySig, src.NumTypes())
	}

	cloneFB := origF.CloneInto(dst)
	cloneFB.SetSigID(dstOnlySig)
	// AddFunc rejects duplicate symbol; ReplaceFunc replaces F in place while keeping Run intact.
	assertPanics(t, "AddFunc duplicate F", func() { dst.AddFunc(cloneFB) })
	newF := dst.ReplaceFunc(cloneFB)
	assertPanics(t, "mutate committed ReplaceFunc builder", func() { cloneFB.SetPolicy(0) })

	if dst.NumFuncs() != 2 || dst.FuncAt(0) != newF || dst.FuncAt(1) != origRun {
		t.Fatalf("ReplaceFunc did not preserve deterministic order: num=%d [0]=%v [1]=%v",
			dst.NumFuncs(), dst.FuncAt(0), dst.FuncAt(1))
	}
	if !dst.OwnsFunc(newF) || dst.OwnsFunc(origRun) || !src.OwnsFunc(origRun) {
		t.Fatal("unexpected OwnsFunc ownership results for cloned vs retained functions")
	}

	// Retained Run's OpCall resolves via dst to the replaced F (never stale or hijacked).
	callVal := dst.Func("example.com/demo.Run").Value(callID)
	if callVal.Op() != goir.OpCall || callVal.SymName() != "example.com/demo.F" {
		t.Fatalf("unexpected retained OpCall: op=%v sym=%q", callVal.Op(), callVal.SymName())
	}
	resolvedInDst := dst.Func(callVal.SymName())
	if resolvedInDst != newF || resolvedInDst.Sig().ID() != dstOnlySig || resolvedInDst.Sig().NumParams() != 2 {
		t.Fatalf("OpCall in dst did not resolve to replaced F: got sym=%q params=%d",
			resolvedInDst.Sym(), resolvedInDst.Sig().NumParams())
	}
	if resolvedInSrc := src.Func(callVal.SymName()); resolvedInSrc != origF || resolvedInSrc.Sig().NumParams() != 1 {
		t.Fatalf("OpCall in src changed unexpectedly: got params=%d", resolvedInSrc.Sig().NumParams())
	}
	if missing := dst.Func("example.com/demo.Missing"); missing.Valid() {
		t.Fatal("missing symbol must return invalid Func handle")
	}

	// Mutating Global/EmbedBlob payloads on dst must not mutate frozen src,
	// and EmbedBlob.SetData synchronously updates dst's SHA256().
	gDst := dst.Global(0)
	gDst.SetData([]byte{42, 43, 44})
	gDst.Const = true
	dst.SetGlobal(0, gDst)

	newEmbed := []byte{77, 78, 79, 80}
	eDst := dst.Embed(0)
	eDst.SetData(newEmbed)
	dst.SetEmbed(0, eDst)

	gCopy := src.Global(0).DataCopy()
	gCopy[0] = 255
	eCopy := src.Embed(0).DataCopy()
	eCopy[0] = 255
	if src.Global(0).DataByte(0) != 1 || src.Global(0).Const {
		t.Fatalf("src.Global(0) mutated through dst/DataCopy: byte0=%d const=%v", src.Global(0).DataByte(0), src.Global(0).Const)
	}
	if src.Embed(0).DataByte(0) != 9 {
		t.Fatalf("src.Embed(0) mutated through dst/DataCopy: byte0=%d", src.Embed(0).DataByte(0))
	}
	if got, want := src.Embed(0).SHA256(), sha256.Sum256(oldEmbed); got != want {
		t.Fatalf("src.Embed(0).SHA256() changed: got %x, want %x", got, want)
	}
	if got, want := dst.Embed(0).SHA256(), sha256.Sum256(newEmbed); got != want {
		t.Fatalf("dst.Embed(0).SHA256() stale after SetData: got %x, want %x", got, want)
	}

	// Overwriting a local Type handle value (or pointer to it) cannot affect src or dst.
	localSig := newF.Sig()
	ptr := &localSig
	*ptr = dst.Type(0)
	if newF.Sig().ID() != dstOnlySig || origF.Sig().ID() != origSig {
		t.Fatalf("local Type handle assignment mutated package type tables")
	}

	// Multi-stage derivation: untouched origRun (originating in src) can still be cloned into stage5.
	stage5 := dst.Derive()
	cloneRun := stage5.ReplaceFunc(origRun.CloneInto(stage5))
	if stage5.Func("example.com/demo.Run") != cloneRun || stage5.Func("example.com/demo.F") != newF {
		t.Fatal("multi-stage derivation lost retained or replaced functions")
	}

	// Frozen EmbedBlob and concurrent Derive() from frozen dst are race-free across workers.
	var wg sync.WaitGroup
	wantDigest := sha256.Sum256(newEmbed)
	wantZeroDigest := sha256.Sum256(nil)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			child := dst.Derive()
			if child.Embed(0).SHA256() != wantDigest || child.Embed(0).DataLen() != len(newEmbed) || child.Embed(0).DataByte(0) != 77 {
				t.Errorf("concurrent frozen EmbedBlob read mismatch")
			}
			if zeroBlob.SHA256() != wantZeroDigest {
				t.Errorf("concurrent zero EmbedBlob SHA256 mismatch")
			}
		}()
	}
	wg.Wait()
}

// TestFMVCloneVariantIntoConfiguresInternalPolicy verifies that creating an
// internal FMV specialization (such as $avx2) from an exported function strips
// PolicyExported by default, applies PolicyNoInline and TargetFeatures("+avx2"),
// and leaves the original exported function's policy untouched.
func TestFMVCloneVariantIntoConfiguresInternalPolicy(t *testing.T) {
	src := goir.NewPackage("example.com/simd", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	sig := src.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := src.NewFuncBuilder("example.com/simd.Dot", sig)
	fb.SetPolicy(goir.PolicyExported | goir.PolicyNoEscape)
	orig := src.AddFunc(fb)

	dst := src.Derive()
	avx2FB := orig.CloneVariantInto(dst, "example.com/simd.Dot$avx2", goir.CloneVariantOpts{
		SetPolicy:      goir.PolicyNoInline,
		TargetFeatures: "+avx2",
	})
	avx2 := dst.AddFunc(avx2FB)

	if avx2.Sym() != "example.com/simd.Dot$avx2" {
		t.Fatalf("avx2.Sym() = %q, want example.com/simd.Dot$avx2", avx2.Sym())
	}
	if avx2.IsExported() {
		t.Fatal("internal FMV variant must strip PolicyExported by default")
	}
	if !avx2.IsNoInline() {
		t.Fatal("FMV variant must carry PolicyNoInline")
	}
	if avx2.Policy()&goir.PolicyNoEscape == 0 {
		t.Fatal("FMV variant should preserve unrelated non-cleared source policy flags (PolicyNoEscape)")
	}
	if avx2.TargetFeatures() != "+avx2" {
		t.Fatalf("avx2.TargetFeatures() = %q, want +avx2", avx2.TargetFeatures())
	}

	// Original exported function must remain completely untouched in both src and dst.
	if !orig.IsExported() || orig.IsNoInline() || orig.TargetFeatures() != "" {
		t.Fatalf("orig policy/features mutated: exported=%v noinline=%v features=%q",
			orig.IsExported(), orig.IsNoInline(), orig.TargetFeatures())
	}
	if dst.Func("example.com/simd.Dot") != orig {
		t.Fatal("dst must retain original exported Dot dispatcher alongside $avx2 variant")
	}

	// Explicitly opting into KeepExported retains PolicyExported when requested.
	exportedAlias := dst.AddFunc(orig.CloneVariantInto(dst, "example.com/simd.DotAlias", goir.CloneVariantOpts{
		KeepExported: true,
		ClearPolicy:  goir.PolicyNoEscape,
	}))
	if !exportedAlias.IsExported() || exportedAlias.Policy()&goir.PolicyNoEscape != 0 {
		t.Fatalf("KeepExported/ClearPolicy mismatch: exported=%v policy=%v", exportedAlias.IsExported(), exportedAlias.Policy())
	}
}

// TestTypeIDUnsignedBoundsRejectsMaxUint32 verifies that TypeID(0xffffffff)
// (which casts to -1 as signed 32-bit int on 386/arm hosts) is rejected in both
// AddFuncType (params & results) and NewFunc across 32-bit and 64-bit hosts.
func TestTypeIDUnsignedBoundsRejectsMaxUint32(t *testing.T) {
	pkg := goir.NewPackage("example.com/bounds", 4, 4)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	const maxTypeID = ^goir.TypeID(0) // 0xffffffff

	assertPanics(t, "AddFuncType param 0xffffffff", func() {
		_ = pkg.AddFuncType([]goir.TypeID{maxTypeID}, nil, directive.CallConvGo, false)
	})
	assertPanics(t, "AddFuncType result 0xffffffff", func() {
		_ = pkg.AddFuncType([]goir.TypeID{i32}, []goir.TypeID{maxTypeID}, directive.CallConvGo, false)
	})
	assertPanics(t, "NewFunc sigID 0xffffffff", func() {
		_ = pkg.NewFunc("example.com/bounds.Bad", maxTypeID)
	})
}

// TestCloneIntoRejectsDivergedBranchesAndFrozenTarget verifies that CloneInto
// rejects sibling-branch cloning (where identical TypeIDs refer to different
// types) and cloning into a frozen target package.
func TestCloneIntoRejectsDivergedBranchesAndFrozenTarget(t *testing.T) {
	root := goir.NewPackage("example.com/branch", 8, 8)
	i32 := root.AddBasicType(goir.TypeInt32)
	baseSig := root.AddFuncType([]goir.TypeID{i32}, nil, directive.CallConvGo, false)
	rootFn := root.NewFunc("example.com/branch.Base", baseSig)

	left := root.Derive()
	right := root.Derive()

	// Same TypeID slot diverges: int32 on left vs int64 on right.
	leftT := left.AddBasicType(goir.TypeInt32)
	rightT := right.AddBasicType(goir.TypeInt64)
	if leftT != rightT {
		t.Fatalf("expected identical TypeID slot on sibling branches, got %d vs %d", leftT, rightT)
	}
	leftSig := left.AddFuncType([]goir.TypeID{leftT}, nil, directive.CallConvGo, false)
	leftFn := left.NewFunc("example.com/branch.LeftOnly", leftSig)

	assertPanics(t, "CloneInto diverged sibling branch", func() {
		_ = leftFn.CloneInto(right)
	})

	// Cloning into an already-frozen package must panic.
	right.Freeze()
	assertPanics(t, "CloneInto frozen target package", func() {
		_ = rootFn.CloneInto(right)
	})
}

// TestTypeConstructorsPopulateLayoutAndGCMetadata verifies that AddBasicType and
// AddFuncType fill exact target Size, Align, and HasPointers across ILP32 (4,4),
// Wasm32 W32/J32 (8,4), and LP64/J64 (8,8).
func TestTypeConstructorsPopulateLayoutAndGCMetadata(t *testing.T) {
	cases := []struct {
		name     string
		wordSize int64
		addrSize int64
		strSize  int64
		goFnSize int64
		cFnSize  int64
		i64Align int64
	}{
		{"ilp32", 4, 4, 8, 8, 4, 4},
		{"wasm32_w32_j32", 8, 4, 16, 16, 4, 8},
		{"lp64_j64", 8, 8, 16, 16, 8, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/abi", tc.wordSize, tc.addrSize)
			strID := pkg.AddBasicType(goir.TypeString)
			uptrID := pkg.AddBasicType(goir.TypeUnsafePtr)
			uintptrID := pkg.AddBasicType(goir.TypeUintptr)
			i64ID := pkg.AddBasicType(goir.TypeInt64)
			c64ID := pkg.AddBasicType(goir.TypeComplex64)
			goFnID := pkg.AddFuncType([]goir.TypeID{strID}, []goir.TypeID{uptrID}, directive.CallConvGo, false)
			cFnID := pkg.AddFuncType([]goir.TypeID{uintptrID}, nil, directive.CallConvCdecl, false)

			strT := pkg.Type(strID)
			if !strT.HasPointers() || strT.Size() != tc.strSize || strT.Align() != tc.wordSize {
				t.Fatalf("TypeString: hasPtrs=%v size=%d align=%d, want true/%d/%d",
					strT.HasPointers(), strT.Size(), strT.Align(), tc.strSize, tc.wordSize)
			}
			uptrT := pkg.Type(uptrID)
			if !uptrT.HasPointers() || uptrT.Size() != tc.wordSize || uptrT.Align() != tc.wordSize {
				t.Fatalf("TypeUnsafePtr: hasPtrs=%v size=%d align=%d, want true/%d/%d",
					uptrT.HasPointers(), uptrT.Size(), uptrT.Align(), tc.wordSize, tc.wordSize)
			}
			uintptrT := pkg.Type(uintptrID)
			if uintptrT.HasPointers() || uintptrT.Size() != tc.wordSize || uintptrT.Align() != tc.wordSize {
				t.Fatalf("TypeUintptr: hasPtrs=%v size=%d align=%d, want false/%d/%d",
					uintptrT.HasPointers(), uintptrT.Size(), uintptrT.Align(), tc.wordSize, tc.wordSize)
			}
			i64T := pkg.Type(i64ID)
			if i64T.HasPointers() || i64T.Size() != 8 || i64T.Align() != tc.i64Align {
				t.Fatalf("TypeInt64: hasPtrs=%v size=%d align=%d, want false/8/%d",
					i64T.HasPointers(), i64T.Size(), i64T.Align(), tc.i64Align)
			}
			c64T := pkg.Type(c64ID)
			if c64T.HasPointers() || c64T.Size() != 8 || c64T.Align() != 4 {
				t.Fatalf("TypeComplex64: hasPtrs=%v size=%d align=%d, want false/8/4",
					c64T.HasPointers(), c64T.Size(), c64T.Align())
			}
			goFnT := pkg.Type(goFnID)
			if !goFnT.HasPointers() || goFnT.Size() != tc.goFnSize || goFnT.Align() != tc.wordSize || goFnT.IsNativeFunc() {
				t.Fatalf("CallConvGo TypeFunc: hasPtrs=%v size=%d align=%d native=%v, want true/%d/%d/false",
					goFnT.HasPointers(), goFnT.Size(), goFnT.Align(), goFnT.IsNativeFunc(), tc.goFnSize, tc.wordSize)
			}
			cFnT := pkg.Type(cFnID)
			if cFnT.HasPointers() || cFnT.Size() != tc.cFnSize || cFnT.Align() != tc.cFnSize || !cFnT.IsNativeFunc() {
				t.Fatalf("CallConvCdecl TypeFunc: hasPtrs=%v size=%d align=%d native=%v, want false/%d/%d/true",
					cFnT.HasPointers(), cFnT.Size(), cFnT.Align(), cFnT.IsNativeFunc(), tc.cFnSize, tc.cFnSize)
			}
		})
	}
}

func BenchmarkPackageNewFuncAndReplaceFunc(b *testing.B) {
	for _, n := range []int{1000, 5000, 10000} {
		names := make([]string, n)
		for i := range n {
			names[i] = fmt.Sprintf("example.com/bulk.F%05d", i)
		}
		b.Run(fmt.Sprintf("newfunc=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				pkg := goir.NewPackage("example.com/bulk", 8, 8)
				sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
				for _, sym := range names {
					pkg.NewFunc(sym, sig)
				}
			}
		})
		b.Run(fmt.Sprintf("replace=%d", n), func(b *testing.B) {
			src := goir.NewPackage("example.com/bulk", 8, 8)
			sig := src.AddFuncType(nil, nil, directive.CallConvGo, false)
			for _, sym := range names {
				src.NewFunc(sym, sig)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				dst := src.Derive()
				for i := range dst.NumFuncs() {
					dst.ReplaceFunc(dst.FuncAt(i).CloneInto(dst))
				}
			}
		})
	}
}

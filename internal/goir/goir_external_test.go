package goir_test

import (
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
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

// TestExternalDeriveRetainsSiblingFuncsAndIsolatesPayloads verifies from outside
// package goir that:
//  1. Deriving dst from src retains untouched functions (G) while ReplaceFunc
//     substitutes only the modified function (F) with a dst-only signature,
//     preserving deterministic FuncAt order and O(1) Func lookup.
//  2. AddFunc(nil) panics in agreement with its doc contract.
//  3. Global and EmbedBlob payloads cannot alias writes back to src, and
//     EmbedBlob.SetData atomically recomputes SHA256() on dst while leaving src intact.
//  4. Local Type handle reassignment never mutates src or dst type tables.
func TestExternalDeriveRetainsSiblingFuncsAndIsolatesPayloads(t *testing.T) {
	src := goir.NewPackage("example.com/demo", 8, 8)
	_ = src.AddBasicType(goir.TypeVoid)
	i32 := src.AddBasicType(goir.TypeInt32)
	i64 := src.AddBasicType(goir.TypeInt64)
	origSig := src.AddFuncType([]goir.TypeID{i32}, []goir.TypeID{i32}, directive.CallConvGo, false)
	origF := src.NewFunc("example.com/demo.F", origSig)
	origG := src.NewFunc("example.com/demo.G", origSig)

	assertPanics(t, "AddFunc(nil)", func() { src.AddFunc(nil) })
	assertPanics(t, "ReplaceFunc(nil)", func() { src.ReplaceFunc(nil) })

	var g0 goir.Global
	g0.Sym = "example.com/demo.buf"
	g0.SetData([]byte{1, 2, 3})
	src.Globals = []goir.Global{g0}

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
	src.Embeds = []goir.EmbedBlob{e0}

	dst := src.Derive()
	// Allocate a new signature ONLY in dst so its TypeID is out of range for src.
	dstOnlySig := dst.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	if int(dstOnlySig) < src.NumTypes() {
		t.Fatalf("dstOnlySig (%d) must not exist in src (NumTypes=%d)", dstOnlySig, src.NumTypes())
	}

	cloneF := origF.CloneInto(dst)
	cloneF.SigID = dstOnlySig
	// AddFunc rejects duplicate symbol; ReplaceFunc replaces F in place while keeping G intact.
	assertPanics(t, "AddFunc duplicate F", func() { dst.AddFunc(cloneF) })
	dst.ReplaceFunc(cloneF)

	if dst.NumFuncs() != 2 || dst.FuncAt(0) != cloneF || dst.FuncAt(1) != origG {
		t.Fatalf("ReplaceFunc did not preserve deterministic order: num=%d [0]=%v [1]=%v",
			dst.NumFuncs(), dst.FuncAt(0), dst.FuncAt(1))
	}
	if dst.Func("example.com/demo.F") != cloneF {
		t.Fatal("dst.Func(F) must return replaced cloned function")
	}
	if dst.Func("example.com/demo.G") != origG {
		t.Fatalf("dst.Func(G) = %v, want untouched origG %v", dst.Func("example.com/demo.G"), origG)
	}
	if !dst.OwnsFunc(cloneF) || dst.OwnsFunc(origG) || !src.OwnsFunc(origG) {
		t.Fatal("unexpected OwnsFunc ownership results for cloned vs retained functions")
	}
	if src.Func("example.com/demo.F") != origF {
		t.Fatal("src.Func(F) must remain original function")
	}
	if cloneF.Sig().ID() != dstOnlySig || cloneF.Sig().NumParams() != 2 || cloneF.Sig().ParamID(0) != i64 {
		t.Fatalf("cloneF.Sig() failed to resolve dst-only type %d: got id=%d params=%d",
			dstOnlySig, cloneF.Sig().ID(), cloneF.Sig().NumParams())
	}
	if origF.Sig().ID() != origSig || origF.Sig().NumParams() != 1 || origF.Sig().ParamID(0) != i32 {
		t.Fatalf("origF.Sig() changed unexpectedly: got id=%d params=%d p0=%d",
			origF.Sig().ID(), origF.Sig().NumParams(), origF.Sig().ParamID(0))
	}

	// Mutating Global/EmbedBlob payloads on dst or returned DataCopy slices must not mutate src,
	// and EmbedBlob.SetData must synchronously update dst's SHA256() digest.
	dst.Globals[0].SetData([]byte{42, 43, 44})
	dst.Globals[0].Const = true
	newEmbed := []byte{77, 78, 79, 80}
	dst.Embeds[0].SetData(newEmbed)
	gCopy := src.Globals[0].DataCopy()
	gCopy[0] = 255
	eCopy := src.Embeds[0].DataCopy()
	eCopy[0] = 255
	if src.Globals[0].DataByte(0) != 1 || src.Globals[0].Const {
		t.Fatalf("src.Globals[0] mutated through dst/DataCopy: byte0=%d const=%v", src.Globals[0].DataByte(0), src.Globals[0].Const)
	}
	if src.Embeds[0].DataByte(0) != 9 {
		t.Fatalf("src.Embeds[0] mutated through dst/DataCopy: byte0=%d", src.Embeds[0].DataByte(0))
	}
	if got, want := src.Embeds[0].SHA256(), sha256.Sum256(oldEmbed); got != want {
		t.Fatalf("src.Embeds[0].SHA256() changed: got %x, want %x", got, want)
	}
	if got, want := dst.Embeds[0].SHA256(), sha256.Sum256(newEmbed); got != want {
		t.Fatalf("dst.Embeds[0].SHA256() stale after SetData: got %x, want %x", got, want)
	}

	// Overwriting a local Type handle value (or pointer to it) cannot affect src or dst.
	localSig := cloneF.Sig()
	ptr := &localSig
	*ptr = dst.Type(0)
	if cloneF.Sig().ID() != dstOnlySig || origF.Sig().ID() != origSig {
		t.Fatalf("local Type handle assignment mutated package type tables")
	}

	// Multi-stage derivation: untouched origG (originating in src) can still be cloned into stage5 derived from dst.
	stage5 := dst.Derive()
	cloneG := origG.CloneInto(stage5)
	stage5.ReplaceFunc(cloneG)
	if stage5.Func("example.com/demo.G") != cloneG || stage5.Func("example.com/demo.F") != cloneF {
		t.Fatal("multi-stage derivation lost retained or replaced functions")
	}

	// Frozen EmbedBlob supports race-free concurrent reads across workers (both initialized and zero blobs).
	var wg sync.WaitGroup
	wantDigest := sha256.Sum256(newEmbed)
	wantZeroDigest := sha256.Sum256(nil)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if dst.Embeds[0].SHA256() != wantDigest || dst.Embeds[0].DataLen() != len(newEmbed) || dst.Embeds[0].DataByte(0) != 77 {
				t.Errorf("concurrent frozen EmbedBlob read mismatch")
			}
			if zeroBlob.SHA256() != wantZeroDigest {
				t.Errorf("concurrent zero EmbedBlob SHA256 mismatch")
			}
		}()
	}
	wg.Wait()
}

// TestRenameFuncAndCloneIntoAsPreserveIndexUniqueness verifies from outside
// package goir that function symbols are read-only via Sym(), renaming through
// Package.RenameFunc updates the symbol index atomically and rejects duplicates
// and unowned retained parent functions, and CloneIntoAs supports specialized
// sibling clones (such as FMV variants).
func TestRenameFuncAndCloneIntoAsPreserveIndexUniqueness(t *testing.T) {
	pkg := goir.NewPackage("example.com/ren", 8, 8)
	sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	f := pkg.NewFunc("example.com/ren.F", sig)
	if f.Sym() != "example.com/ren.F" {
		t.Fatalf("f.Sym() = %q, want example.com/ren.F", f.Sym())
	}

	// Rename F -> G through Package.RenameFunc: old symbol disappears, new symbol resolves,
	// FuncAt order is preserved, and duplicate registration of G is rejected.
	pkg.RenameFunc(f, "example.com/ren.G")
	if f.Sym() != "example.com/ren.G" {
		t.Fatalf("after rename f.Sym() = %q, want example.com/ren.G", f.Sym())
	}
	if pkg.Func("example.com/ren.F") != nil {
		t.Fatal("old symbol F must resolve to nil after RenameFunc")
	}
	if pkg.Func("example.com/ren.G") != f || pkg.FuncAt(0) != f || pkg.NumFuncs() != 1 {
		t.Fatal("new symbol G must resolve to f at deterministic slot 0")
	}
	assertPanics(t, "NewFunc duplicate after RenameFunc", func() {
		_ = pkg.NewFunc("example.com/ren.G", sig)
	})

	// Registering another function H and attempting to rename H -> G must fail without
	// corrupting either H or G in the symbol index.
	h := pkg.NewFunc("example.com/ren.H", sig)
	assertPanics(t, "RenameFunc to existing symbol G", func() {
		pkg.RenameFunc(h, "example.com/ren.G")
	})
	if pkg.Func("example.com/ren.H") != h || pkg.Func("example.com/ren.G") != f {
		t.Fatal("failed RenameFunc must leave existing symbol index intact")
	}

	// Idempotent rename to the same name is a safe no-op; empty symbol panics.
	pkg.RenameFunc(h, "example.com/ren.H")
	assertPanics(t, "RenameFunc empty symbol", func() {
		pkg.RenameFunc(h, "")
	})

	// In a derived package, renaming a retained unmodified parent function without cloning
	// must panic (protecting src's symbol index); CloneIntoAs cleanly creates a new variant.
	dst := pkg.Derive()
	assertPanics(t, "RenameFunc retained parent func in dst", func() {
		dst.RenameFunc(f, "example.com/ren.G2")
	})
	if pkg.Func("example.com/ren.G") != f {
		t.Fatal("rejected RenameFunc in dst corrupted src")
	}

	// An unregistered clone owned by dst must be added/replaced before RenameFunc.
	unreg := f.CloneInto(dst)
	assertPanics(t, "RenameFunc unregistered clone in dst", func() {
		dst.RenameFunc(unreg, "example.com/ren.Unreg")
	})

	fmv := f.CloneIntoAs(dst, "example.com/ren.G$avx2")
	dst.AddFunc(fmv)
	if dst.Func("example.com/ren.G$avx2") != fmv || dst.Func("example.com/ren.G") != f || pkg.Func("example.com/ren.G$avx2") != nil {
		t.Fatal("CloneIntoAs + AddFunc failed to isolate specialized clone in dst")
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

// TestCloneIntoRejectsDivergedBranchesAndPostForkMutation verifies that CloneInto
// rejects sibling-branch cloning (where identical TypeIDs can refer to different
// types) and post-fork ancestor growth instead of silently reinterpreting TypeIDs.
func TestCloneIntoRejectsDivergedBranchesAndPostForkMutation(t *testing.T) {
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

	// Mutating root after fork invalidates downstream dst as a compatible target for rootFn.
	_ = root.AddBasicType(goir.TypeString)
	assertPanics(t, "CloneInto after ancestor post-fork growth", func() {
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

package reflectdata_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestSharedPtrHashDedupAndNoInlineThunkAndMinimalDeferDesc(t *testing.T) {
	pkg := goir.NewPackage("example.com/rtticompact", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)

	aT := pkg.DeclareNamedType("example.com/rtticompact.Alpha")
	pkg.CompleteStructType(aT, []goir.FieldDesc{{Name: "X", TypeID: i64T, Offset: 0}})
	bT := pkg.DeclareNamedType("example.com/rtticompact.Beta")
	pkg.CompleteStructType(bT, []goir.FieldDesc{{Name: "Y", TypeID: i64T, Offset: 0}})
	ptrA := pkg.AddPointerType(aT)
	ptrB := pkg.AddPointerType(bT)
	_ = pkg.AddMapType(ptrA, i64T)
	_ = pkg.AddMapType(ptrB, i64T)

	// Compiler-synthesized coroutine defer state struct must emit a minimal GC-only descriptor.
	defSt := pkg.DeclareNamedType("example.com/rtticompact.Work$deferState")
	pkg.CompleteStructType(defSt, []goir.FieldDesc{{Name: "Mask", TypeID: i64T, Offset: 0}, {Name: "P", TypeID: ptrA, Offset: 8}})

	// Value-receiver method so rtti.thunk.* is synthesized.
	mSig := pkg.AddFuncType([]goir.TypeID{aT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("(example.com/rtticompact.Alpha).Get", mSig)
	b0 := fb.NewBlock()
	b0.Set(goir.Ret(b0.AddConstInt(i64T, 1).ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	if hA, hB := reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(ptrA)), reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(ptrB)); hA != "rtti.hash.mem8" || hA != hB {
		t.Fatalf("pointer types *Alpha and *Beta must share rtti.hash.mem8, got %q and %q", hA, hB)
	}
	if hvA, hvB := reflectdata.HashValSymbol(pkg.PkgPath(), pkg.Type(ptrA)), reflectdata.HashValSymbol(pkg.PkgPath(), pkg.Type(ptrB)); hvA != "rtti.hashval.mem8" || hvA != hvB {
		t.Fatalf("pointer types *Alpha and *Beta must share rtti.hashval.mem8, got %q and %q", hvA, hvB)
	}

	cgu := lir.NewCGU("example.com/rtticompact", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: false}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Verify rtti.thunk forwarding call carries FlagNoInline so LLVM does not duplicate method bodies.
	thunk := cgu.Func(reflectdata.ThunkSymbol("(example.com/rtticompact.Alpha).Get"))
	if thunk == nil {
		t.Fatal("missing rtti.thunk for Alpha.Get")
	}
	foundForward := false
	for bi := range thunk.NumBlocks() {
		b := thunk.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "(example.com/rtticompact.Alpha).Get" {
				foundForward = true
				if !v.HasFlag(lir.FlagNoInline) {
					t.Fatal("rtti.thunk forwarding call must carry lir.FlagNoInline")
				}
			}
		}
	}
	if !foundForward {
		t.Fatal("rtti.thunk missing forwarding call to Alpha.Get")
	}

	// Verify $deferState emits minimal LinkInternal descriptor with 0 $fields and 0 typelinks entry.
	defSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(defSt))
	var defG *lir.Global
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if g.Sym == defSym {
			defG = g
		}
		if g.Sym == defSym+"$fields" {
			t.Fatalf("$deferState must not emit $fields global %q", g.Sym)
		}
	}
	if defG == nil {
		t.Fatalf("missing minimal descriptor %q", defSym)
	}
	if defG.Linkage != lir.LinkInternal || defG.Vis != lir.VisHidden {
		t.Fatalf("$deferState linkage/vis = (%v,%v), want (LinkInternal,VisHidden)", defG.Linkage, defG.Vis)
	}
	// Minimal descriptor: 48B abi.Type header + 3B empty abi.Name aligned to 8B = 56B.
	if len(defG.Data) > 56 {
		t.Fatalf("$deferState descriptor size = %d B, want <= 56 B", len(defG.Data))
	}
}

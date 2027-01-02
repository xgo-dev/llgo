package reflectdata_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

func TestDisableMemProfileEagerRTTINoDanglingRelocs(t *testing.T) {
	pkg := goir.NewPackage("runtime", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)

	// Recursive pruned profiler struct + composite types referencing it.
	bucketT := pkg.DeclareNamedType("runtime.gcMProfBucket")
	ptrBucketT := pkg.AddPointerType(bucketT)
	pkg.CompleteStructType(bucketT, []goir.FieldDesc{
		{Name: "next", PkgPath: "runtime", TypeID: ptrBucketT, Offset: 0},
		{Name: "size", PkgPath: "runtime", TypeID: intT, Offset: 8},
	})
	arrBucketT := pkg.AddArrayType(bucketT, 4)
	_ = pkg.AddPointerType(arrBucketT)
	_ = pkg.AddSliceType(ptrBucketT)
	_ = pkg.AddMapType(intT, ptrBucketT)
	_ = pkg.AddFuncType([]goir.TypeID{ptrBucketT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	_ = pkg.AddStructType("", []goir.FieldDesc{
		{Name: "b", PkgPath: "runtime", TypeID: ptrBucketT, Offset: 0},
	})

	// Mutual recursion cycle with one branch reaching gcMProfBucket.
	cycA := pkg.DeclareNamedType("runtime.cycA")
	cycB := pkg.DeclareNamedType("runtime.cycB")
	ptrCycA := pkg.AddPointerType(cycA)
	ptrCycB := pkg.AddPointerType(cycB)
	pkg.CompleteStructType(cycA, []goir.FieldDesc{
		{Name: "b", PkgPath: "runtime", TypeID: ptrCycB, Offset: 0},
		{Name: "m", PkgPath: "runtime", TypeID: ptrBucketT, Offset: 8},
	})
	pkg.CompleteStructType(cycB, []goir.FieldDesc{
		{Name: "a", PkgPath: "runtime", TypeID: ptrCycA, Offset: 0},
	})

	// Unrelated cyclic runtime type must still be emitted cleanly.
	liveT := pkg.DeclareNamedType("runtime.liveNode")
	ptrLiveT := pkg.AddPointerType(liveT)
	pkg.CompleteStructType(liveT, []goir.FieldDesc{
		{Name: "next", PkgPath: "runtime", TypeID: ptrLiveT, Offset: 0},
		{Name: "val", PkgPath: "runtime", TypeID: intT, Offset: 8},
	})

	pkg.Freeze()

	cgu := lir.NewCGU("runtime", 8)
	err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		DemandDriven:      false, // eager mode (facts == nil)
		DisableMemProfile: true,
	})
	if err != nil {
		t.Fatalf("reflectdata.Lower(eager, DisableMemProfile=true): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(): %v", err)
	}

	liveSym := reflectdata.TypeSymbol("runtime", pkg.Type(liveT))
	defined := make(map[string]bool, len(cgu.Globals))
	hasLive := false
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if !g.ExternDecl {
			defined[g.Sym] = true
		}
		if strings.Contains(g.Sym, "gcMProf") {
			t.Fatalf("eager RTTI unexpectedly emitted gcMProf global %s", g.Sym)
		}
		if g.Sym == liveSym {
			hasLive = true
		}
	}
	if !hasLive {
		t.Fatalf("eager RTTI failed to emit unrelated runtime.liveNode descriptor (%s)", liveSym)
	}

	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		for _, rel := range g.Relocs {
			if strings.Contains(rel.Sym, "gcMProf") {
				t.Fatalf("global %s has dangling relocation to pruned %s", g.Sym, rel.Sym)
			}
			if strings.HasPrefix(rel.Sym, "rtti.type.") && !defined[rel.Sym] {
				t.Fatalf("global %s has unresolved local RTTI relocation to %s", g.Sym, rel.Sym)
			}
		}
	}
}

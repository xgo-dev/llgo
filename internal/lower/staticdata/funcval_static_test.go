package staticdata_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
)

func TestLowerGlobalRelocFuncValAndPrunedGlobals(t *testing.T) {
	pkg := goir.NewPackage("example.com/fv", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	goFnT := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	cFnT := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvCdecl, false)
	arr2T := pkg.AddArrayType(goFnT, 2)

	// Define regular Go func, defined native func (gets $go wrapper), and dead Go func.
	for _, item := range []struct {
		sym string
		sig goir.TypeID
	}{
		{"example.com/fv.LiveGo", goFnT},
		{"example.com/fv.LiveNative", cFnT},
		{"example.com/fv.DeadGo", goFnT},
	} {
		fb := pkg.NewFuncBuilder(item.sym, item.sig)
		b0 := fb.NewBlock()
		c1 := b0.AddConstInt(intT, 1)
		b0.Set(goir.Ret(c1.ID()))
		pkg.AddFunc(fb)
	}

	gLive := goir.Global{Sym: "example.com/fv.LiveTable", TypeID: arr2T, Align: 8}
	gLive.SetData(make([]byte, 16))
	gLive.SetRelocs([]goir.GlobalReloc{
		{Offset: 0, Sym: "example.com/fv.LiveGo", Kind: goir.GlobalRelocFuncVal},
		{Offset: 8, Sym: "example.com/fv.LiveNative", Kind: goir.GlobalRelocFuncVal},
	})
	pkg.AddGlobal(gLive)

	gDead := goir.Global{Sym: "example.com/fv.DeadTable", TypeID: goFnT, Align: 8}
	gDead.SetData(make([]byte, 8))
	gDead.SetRelocs([]goir.GlobalReloc{
		{Offset: 0, Sym: "example.com/fv.DeadGo", Kind: goir.GlobalRelocFuncVal},
	})
	pkg.AddGlobal(gDead)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/fv", 8)
	err := staticdata.Lower(pkg, cgu, staticdata.Options{
		PrunedGlobals: map[string]bool{"example.com/fv.DeadTable": true},
	})
	if err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	if findGlobal(cgu, "example.com/fv.DeadTable") != nil {
		t.Fatal("DeadTable must be omitted when listed in PrunedGlobals")
	}
	if findGlobal(cgu, "example.com/fv.DeadGo$fval") != nil {
		t.Fatal("DeadGo$fval must NOT be interned for pruned DeadTable")
	}

	liveG := findGlobal(cgu, "example.com/fv.LiveTable")
	if liveG == nil || len(liveG.Relocs) != 2 {
		t.Fatalf("expected LiveTable with 2 relocs, got %+v", liveG)
	}
	if liveG.Relocs[0].Sym != "example.com/fv.LiveGo$fval" {
		t.Fatalf("reloc[0] = %q, want LiveGo$fval", liveG.Relocs[0].Sym)
	}
	if liveG.Relocs[1].Sym != "example.com/fv.LiveNative$go$fval" {
		t.Fatalf("reloc[1] = %q, want LiveNative$go$fval", liveG.Relocs[1].Sym)
	}

	for _, tc := range []struct {
		fvalSym   string
		targetSym string
	}{
		{"example.com/fv.LiveGo$fval", "example.com/fv.LiveGo"},
		{"example.com/fv.LiveNative$go$fval", "example.com/fv.LiveNative$go"},
	} {
		fg := findGlobal(cgu, tc.fvalSym)
		if fg == nil {
			t.Fatalf("missing interned funcval global %q", tc.fvalSym)
		}
		if fg.Linkage != lir.LinkOnceODR || fg.Vis != lir.VisHidden || !fg.Const || !fg.UnnamedAddr {
			t.Fatalf("%q attrs mismatch: linkage=%v vis=%v const=%v unnamed=%v",
				tc.fvalSym, fg.Linkage, fg.Vis, fg.Const, fg.UnnamedAddr)
		}
		if len(fg.Relocs) != 1 || fg.Relocs[0].Offset != 0 || fg.Relocs[0].Sym != tc.targetSym {
			t.Fatalf("%q relocs = %+v, want target %q", tc.fvalSym, fg.Relocs, tc.targetSym)
		}
	}
}

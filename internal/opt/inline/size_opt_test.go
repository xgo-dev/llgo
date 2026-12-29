package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
)

func TestSizeOptInlinerDiscipline(t *testing.T) {
	buildPkg := func() (*goir.Package, *ipa.ProgramFacts) {
		pkg := goir.NewPackage("example.com/szinl", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		anyT := pkg.AddInterfaceType("", nil)
		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		suspSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		// 1. Tiny leaf getter (cost ~ 3): should inline even at multiple sites under -Os.
		fbTiny := pkg.NewFuncBuilder("example.com/szinl.tinyAdd", fnSig)
		bt := fbTiny.NewBlock()
		bt.Set(goir.Ret(bt.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbTiny.Param(0), bt.AddConstInt(i64, 1).ID()).ID()))
		pkg.AddFunc(fbTiny)

		// 2. Medium leaf (~24 ops): inlines at -O2 multi-site, rejected at -Os multi-site.
		fbMed := pkg.NewFuncBuilder("example.com/szinl.medLeaf", fnSig)
		bm := fbMed.NewBlock()
		acc := fbMed.Param(0)
		c1 := bm.AddConstInt(i64, 1).ID()
		for range 22 {
			acc = bm.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1).ID()
		}
		bm.Set(goir.Ret(acc))
		pkg.AddFunc(fbMed)

		// 3. Callee with cold panic path: inlines at -O2, rejected at multi-site -Os.
		fbPanic := pkg.NewFuncBuilder("example.com/szinl.checkedAdd", fnSig)
		bp0 := fbPanic.NewBlock()
		bpCold := fbPanic.NewBlock()
		bpFast := fbPanic.NewBlock()
		lt := bp0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, fbPanic.Param(0), bp0.AddConstInt(i64, 0).ID())
		bp0.Set(goir.If(lt.ID(), bpCold.BlockID(), bpFast.BlockID()))
		nilAny := bpCold.AddConstNil(anyT).ID()
		_, _ = bpCold.AddMemOp(goir.OpPanic, fbPanic.InitMem(), 0, 0, 0, nil, nilAny)
		bpCold.Set(goir.Exit(nilAny))
		bpFast.Set(goir.Ret(bpFast.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbPanic.Param(0), bpFast.AddConstInt(i64, 1).ID()).ID()))
		pkg.AddFunc(fbPanic)

		// 4. MaySuspend callee called from two sites (must not inline under -Os).
		fbSusp := pkg.NewFuncBuilder("example.com/szinl.suspHelper", suspSig)
		bs := fbSusp.NewBlock()
		rv, _ := bs.AddMemOp(goir.OpChanRecv, fbSusp.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbSusp.Param(0))
		bs.Set(goir.Ret(bs.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, rv[0].ID(), fbSusp.Param(1)).ID()))
		pkg.AddFunc(fbSusp)

		symTiny := pkg.AddSymbol("example.com/szinl.tinyAdd")
		symMed := pkg.AddSymbol("example.com/szinl.medLeaf")
		symPanic := pkg.AddSymbol("example.com/szinl.checkedAdd")
		symSusp := pkg.AddSymbol("example.com/szinl.suspHelper")

		// Caller A and B both call tinyAdd, medLeaf, checkedAdd, and suspHelper.
		for _, cname := range []string{"example.com/szinl.CallerA", "example.com/szinl.CallerB"} {
			fc := pkg.NewFuncBuilder(cname, suspSig)
			cb := fc.NewBlock()
			m := fc.InitMem()
			r1, m1 := cb.AddCall(m, symTiny, []goir.TypeID{i64}, fc.Param(1))
			r2, m2 := cb.AddCall(m1.ID(), symMed, []goir.TypeID{i64}, r1[0].ID())
			r3, m3 := cb.AddCall(m2.ID(), symPanic, []goir.TypeID{i64}, r2[0].ID())
			r4, _ := cb.AddCall(m3.ID(), symSusp, []goir.TypeID{i64}, fc.Param(0), r3[0].ID())
			cb.Set(goir.Ret(r4[0].ID()))
			pkg.AddFunc(fc)
		}

		pkg.Freeze()
		sum := goir.ComputeSummary(pkg)
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{9})
		return pkg, facts
	}

	// Default (-O2): all four callees inline into CallerA.
	pkgO2, factsO2 := buildPkg()
	workO2 := pkgO2.Derive()
	if err := inline.Run(workO2, factsO2, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run(-O2): %v", err)
	}
	irO2 := workO2.Func("example.com/szinl.CallerA").String()
	for _, sym := range []string{"tinyAdd", "medLeaf", "checkedAdd", "suspHelper"} {
		if strings.Contains(irO2, sym) {
			t.Fatalf("-O2 expected %s inlined into CallerA:\n%s", sym, irO2)
		}
	}

	// OptimizeSize (-Os): tinyAdd inlines; medLeaf, checkedAdd, and suspHelper stay out-of-line.
	pkgOs, factsOs := buildPkg()
	workOs := pkgOs.Derive()
	if err := inline.Run(workOs, factsOs, inline.Options{OptimizeSize: true}); err != nil {
		t.Fatalf("inline.Run(-Os): %v", err)
	}
	if err := workOs.Verify(); err != nil {
		t.Fatalf("workOs.Verify: %v", err)
	}
	irOs := workOs.Func("example.com/szinl.CallerA").String()
	if strings.Contains(irOs, "tinyAdd") {
		t.Fatalf("-Os expected tinyAdd inlined into CallerA:\n%s", irOs)
	}
	for _, sym := range []string{"medLeaf", "checkedAdd", "suspHelper"} {
		if !strings.Contains(irOs, sym) {
			t.Fatalf("-Os must NOT inline multi-site %s into CallerA:\n%s", sym, irOs)
		}
	}
}

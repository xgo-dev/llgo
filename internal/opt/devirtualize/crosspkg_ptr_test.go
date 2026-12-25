package devirtualize_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
)

func buildCrossPkgHiddenMethod(pkgPath, structName, methodName string) (*goir.Package, string) {
	p := goir.NewPackage(pkgPath, 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	st := p.AddStructType(pkgPath+"."+structName, []goir.FieldDesc{
		{Name: "count", PkgPath: pkgPath, TypeID: i64},
	})
	ptrSt := p.AddPointerType(st)
	sig := p.AddFuncType([]goir.TypeID{ptrSt, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	sym := "(*" + pkgPath + "." + structName + ")." + methodName
	fb := p.NewFuncBuilder(sym, sig)
	b0 := fb.NewBlock()
	b0.Set(goir.Ret(fb.Param(1)))
	_ = p.AddFunc(fb)
	p.Freeze()
	return p, sym
}

func TestDevirtualizeCrossPkgPointerReceiverMonoAndBi(t *testing.T) {
	implA, symA := buildCrossPkgHiddenMethod("example.com/impl", "HiddenA", "Write")
	implB, symB := buildCrossPkgHiddenMethod("example.com/impl2", "HiddenB", "Write")
	readBody := func(sym string) (goir.Func, bool) {
		if f := implA.Func(sym); f.Valid() {
			return f, true
		}
		if f := implB.Func(sym); f.Valid() {
			return f, true
		}
		return goir.Func{}, false
	}

	buildCallerPkg := func() *goir.Package {
		p := goir.NewPackage("example.com/caller", 8, 8)
		i64 := p.AddBasicType(goir.TypeInt64)
		ifaceT := p.AddInterfaceType("example.com/caller.Writer", nil)
		symSlot := p.AddSymbol("Write(int64)int64")
		sig := p.AddFuncType([]goir.TypeID{ifaceT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/caller.Send", sig)
		b0 := fb.NewBlock()
		res, _ := b0.AddMemOp(goir.OpIfaceCall, fb.InitMem(), 0, symSlot, 0, []goir.TypeID{i64}, fb.Param(0), fb.Param(1))
		b0.Set(goir.Ret(res[0].ID()))
		_ = p.AddFunc(fb)
		p.Freeze()
		return p
	}

	// 1. Cross-package monomorphic pointer-receiver devirtualization.
	callerMono := buildCallerPkg()
	factsMono := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/caller",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "example.com/caller.Send", IsRoot: true, DirectCalls: []string{"example.com/impl.Seed"}, IfaceCallSlots: []string{"Write(int64)int64"}}},
		},
		{
			PkgPath:    "example.com/impl",
			Reach:      &goir.ReachSummary{InitPure: true},
			Funcs:      []goir.FuncSummary{{Sym: "example.com/impl.Seed"}, {Sym: symA}},
			BoxedImpls: []goir.IfaceImpl{{SlotKey: "Write(int64)int64", ConcreteMethod: symA}},
		},
	}, ipa.PlanOptions{EntryID: "example.com/caller"})
	workMono := callerMono.Derive()
	if err := devirtualize.Run(workMono, factsMono, devirtualize.Options{ReadBody: readBody}); err != nil {
		t.Fatalf("devirtualize mono failed: %v", err)
	}
	if err := workMono.Verify(); err != nil {
		t.Fatalf("workMono.Verify failed: %v", err)
	}
	fnMono := workMono.Func("example.com/caller.Send")
	var sawDirectCall, sawUnsafeData, sawIfaceCall bool
	for bi := range fnMono.NumBlocks() {
		b := fnMono.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpCall:
				if v.SymName() == symA {
					sawDirectCall = true
				}
			case goir.OpIfaceData:
				if v.Type().Kind() == goir.TypeUnsafePtr {
					sawUnsafeData = true
				}
			case goir.OpIfaceCall:
				sawIfaceCall = true
			}
		}
	}
	if !sawDirectCall || !sawUnsafeData || sawIfaceCall {
		t.Fatalf("expected cross-pkg mono devirt via unsafe.Pointer (direct=%v, unsafeData=%v, ifaceCall=%v)\n%s",
			sawDirectCall, sawUnsafeData, sawIfaceCall, fnMono.String())
	}

	// 2. Cross-package guarded bimorphic pointer-receiver devirtualization.
	callerBi := buildCallerPkg()
	factsBi := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/caller",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "example.com/caller.Send", IsRoot: true, DirectCalls: []string{"example.com/impl.Seed", "example.com/impl2.Seed"}, IfaceCallSlots: []string{"Write(int64)int64"}}},
		},
		{
			PkgPath:    "example.com/impl",
			Reach:      &goir.ReachSummary{InitPure: true},
			Funcs:      []goir.FuncSummary{{Sym: "example.com/impl.Seed"}, {Sym: symA}},
			BoxedImpls: []goir.IfaceImpl{{SlotKey: "Write(int64)int64", ConcreteMethod: symA}},
		},
		{
			PkgPath:    "example.com/impl2",
			Reach:      &goir.ReachSummary{InitPure: true},
			Funcs:      []goir.FuncSummary{{Sym: "example.com/impl2.Seed"}, {Sym: symB}},
			BoxedImpls: []goir.IfaceImpl{{SlotKey: "Write(int64)int64", ConcreteMethod: symB}},
		},
	}, ipa.PlanOptions{EntryID: "example.com/caller"})
	workBi := callerBi.Derive()
	if err := devirtualize.Run(workBi, factsBi, devirtualize.Options{GuardedWPD: true, ReadBody: readBody}); err != nil {
		t.Fatalf("devirtualize bi failed: %v", err)
	}
	if err := workBi.Verify(); err != nil {
		t.Fatalf("workBi.Verify failed: %v", err)
	}
	fnBi := workBi.Func("example.com/caller.Send")
	var sawA, sawB, sawTypeA, sawTypeB bool
	for bi := range fnBi.NumBlocks() {
		b := fnBi.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpCall:
				if v.SymName() == symA {
					sawA = true
				}
				if v.SymName() == symB {
					sawB = true
				}
			case goir.OpGlobalAddr:
				if v.SymName() == "$type.*example.com/impl.HiddenA" {
					sawTypeA = true
				}
				if v.SymName() == "$type.*example.com/impl2.HiddenB" {
					sawTypeB = true
				}
			}
		}
	}
	if !sawA || !sawB || !sawTypeA || !sawTypeB {
		t.Fatalf("expected cross-pkg guarded bimorphic devirt (sawA=%v, sawB=%v, typeA=%v, typeB=%v)\n%s",
			sawA, sawB, sawTypeA, sawTypeB, fnBi.String())
	}
}

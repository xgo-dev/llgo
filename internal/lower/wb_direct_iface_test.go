package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestWBOptDirectIfaceDStackAndDynamicItab(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	t.Run("DStackDirectIfaceHeapPtrPreservesWB", func(t *testing.T) {
		pkg := goir.NewPackage("main", 8, 8)
		tInt := pkg.AddBasicType(goir.TypeInt)
		tPtrInt := pkg.AddPointerType(tInt)
		tWrap := pkg.AddStructType("main.Wrap", []goir.FieldDesc{
			{Name: "P", TypeID: tPtrInt},
		})
		tAny := pkg.AddInterfaceType("", nil)
		tHolder := pkg.AddStructType("main.Holder", []goir.FieldDesc{
			{Name: "V", TypeID: tAny},
		})
		tPtrHolder := pkg.AddPointerType(tHolder)
		tPtrAny := pkg.AddPointerType(tAny)

		sig := pkg.AddFuncType([]goir.TypeID{tWrap}, []goir.TypeID{tPtrHolder}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("main.storeDirect", sig)
		b0 := fb.NewBlock()

		// Fresh heap-allocated Holder.
		hVals, mem := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, tHolder, []goir.TypeID{tPtrHolder})
		// Non-escaping OpMakeIface flagged FlagDStack on a direct-iface struct
		// whose sole field holds a heap pointer from param 0.
		ifcVals, mem := b0.AddMemOp(goir.OpMakeIface, mem.ID(), 0, 0, tWrap, []goir.TypeID{tAny}, fb.Param(0))
		ifcVals[0].Arg(0).AddFlags(goir.FlagDStack)

		fAddr := b0.AddOp(goir.OpFieldAddr, tPtrAny, ssa.NoValue, 0, 0, 0, hVals[0].ID())
		_, _ = b0.AddMemOp(goir.OpStore, mem.ID(), 0, 0, 0, nil, fAddr.ID(), ifcVals[0].ID())
		b0.Set(goir.Ret(hVals[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		fn := cgu.Func("main.storeDirect")
		if fn == nil {
			t.Fatal("missing main.storeDirect")
		}
		foundWB := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcWriteBarrier" || v.AuxSym == "runtime.gcWriteBarrierRange") {
					foundWB = true
				}
			}
		}
		if !foundWB {
			t.Fatal("FlagDStack on direct-iface OpMakeIface with heap-pointer payload must not elide write barrier")
		}
	})

	t.Run("DynamicItabMakeIfaceStopsFreshCoalescing", func(t *testing.T) {
		pkg := goir.NewPackage("main", 8, 8)
		tInt := pkg.AddBasicType(goir.TypeInt)
		tPtrInt := pkg.AddPointerType(tInt)
		tWrap := pkg.AddStructType("", []goir.FieldDesc{
			{Name: "P", TypeID: tPtrInt},
		})
		mSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		tIface := pkg.AddInterfaceType("main.Doer", []goir.MethodDesc{
			{Name: "Do", SigID: mSig},
		})
		tHolder := pkg.AddStructType("main.TwoSlots", []goir.FieldDesc{
			{Name: "A", TypeID: tPtrInt},
			{Name: "B", TypeID: tIface},
		})
		tPtrHolder := pkg.AddPointerType(tHolder)
		tPtrPtrInt := pkg.AddPointerType(tPtrInt)
		tPtrIface := pkg.AddPointerType(tIface)

		sig := pkg.AddFuncType([]goir.TypeID{tPtrInt, tWrap}, []goir.TypeID{tPtrHolder}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("main.storeDynamicItab", sig)
		b0 := fb.NewBlock()

		hVals, mem := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, tHolder, []goir.TypeID{tPtrHolder})
		fA := b0.AddOp(goir.OpFieldAddr, tPtrPtrInt, ssa.NoValue, 0, 0, 0, hVals[0].ID())
		_, mem = b0.AddMemOp(goir.OpStore, mem.ID(), 0, 0, 0, nil, fA.ID(), fb.Param(0))
		// NoStaticItab does not implement Doer statically, so lowerMakeIface
		// emits a runtime.assertI2ITab safepoint call between the two stores.
		ifcVals, mem := b0.AddMemOp(goir.OpMakeIface, mem.ID(), 0, 0, tWrap, []goir.TypeID{tIface}, fb.Param(1))
		fB := b0.AddOp(goir.OpFieldAddr, tPtrIface, ssa.NoValue, 1, 0, 0, hVals[0].ID())
		_, _ = b0.AddMemOp(goir.OpStore, mem.ID(), 0, 0, 0, nil, fB.ID(), ifcVals[0].ID())
		b0.Set(goir.Ret(hVals[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		fn := cgu.Func("main.storeDynamicItab")
		if fn == nil {
			t.Fatal("missing main.storeDynamicItab")
		}
		// Ensure a write barrier is emitted BEFORE runtime.assertI2ITab (not
		// coalesced past the safepoint into a single trailing barrier).
		sawWBBeforeAssert := false
		sawAssert := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				if v.AuxSym == "runtime.assertI2ITab" {
					sawAssert = true
				}
				if !sawAssert && (v.AuxSym == "runtime.gcWriteBarrier" || v.AuxSym == "runtime.gcWriteBarrierRange") {
					sawWBBeforeAssert = true
				}
			}
		}
		if !sawAssert {
			t.Fatal("expected dynamic runtime.assertI2ITab call")
		}
		if !sawWBBeforeAssert {
			t.Fatal("write barrier for first store must not be deferred across runtime.assertI2ITab safepoint")
		}
	})
}

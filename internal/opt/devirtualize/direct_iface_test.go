package devirtualize_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
)

func TestDevirtDirectIfacePtrReceiverDeref(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	tInt := pkg.AddBasicType(goir.TypeInt)
	tPtrInt := pkg.AddPointerType(tInt)
	tBox := pkg.AddStructType("main.Box", []goir.FieldDesc{
		{Name: "P", TypeID: tPtrInt},
	})
	tPtrBox := pkg.AddPointerType(tBox)
	mSig := pkg.AddFuncType(nil, []goir.TypeID{tInt}, directive.CallConvGo, false)
	tIface := pkg.AddInterfaceType("main.Getter", []goir.MethodDesc{
		{Name: "Get", SigID: mSig},
	})

	// Value-receiver method func (b Box) Get() int.
	valMethodSig := pkg.AddFuncType([]goir.TypeID{tBox}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	mb := pkg.NewFuncBuilder("(main.Box).Get", valMethodSig)
	mb0 := mb.NewBlock()
	mb0.Set(goir.Ret(mb0.AddConstInt(tInt, 1).ID()))
	pkg.AddFunc(mb)

	slotGet := pkg.InternSymbol("Get()(int)")

	// Caller 1: boxes *Box (pointer to direct-iface aggregate) and invokes Get().
	// Devirtualization to (main.Box).Get MUST emit OpIfaceData<*Box> + OpNilCheck + OpLoad<Box>.
	cPtrSig := pkg.AddFuncType([]goir.TypeID{tPtrBox}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	fbPtr := pkg.NewFuncBuilder("main.callPtr", cPtrSig)
	b0 := fbPtr.NewBlock()
	ifcVals, mem := b0.AddMemOp(goir.OpMakeIface, fbPtr.InitMem(), 0, 0, tPtrBox, []goir.TypeID{tIface}, fbPtr.Param(0))
	resVals, _ := b0.AddMemOp(goir.OpIfaceCall, mem.ID(), 0, slotGet, 0, []goir.TypeID{tInt}, ifcVals[0].ID())
	b0.Set(goir.Ret(resVals[0].ID()))
	pkg.AddFunc(fbPtr)

	// Caller 2: boxes Box directly and invokes Get().
	// Direct-iface value receiver unboxes via OpIfaceData<Box> without OpLoad.
	cValSig := pkg.AddFuncType([]goir.TypeID{tBox}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	fbVal := pkg.NewFuncBuilder("main.callVal", cValSig)
	v0 := fbVal.NewBlock()
	vIfcVals, vMem := v0.AddMemOp(goir.OpMakeIface, fbVal.InitMem(), 0, 0, tBox, []goir.TypeID{tIface}, fbVal.Param(0))
	vResVals, _ := v0.AddMemOp(goir.OpIfaceCall, vMem.ID(), 0, slotGet, 0, []goir.TypeID{tInt}, vIfcVals[0].ID())
	v0.Set(goir.Ret(vResVals[0].ID()))
	pkg.AddFunc(fbVal)

	// Caller 3: opaque interface parameter with RTA monomorphic target (main.Box).Get.
	// Must decline unguarded devirtualization because boxed *Box and boxed Box
	// share target (main.Box).Get with different interface data layouts.
	cOpaqueSig := pkg.AddFuncType([]goir.TypeID{tIface}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	fbOpaque := pkg.NewFuncBuilder("main.callOpaque", cOpaqueSig)
	o0 := fbOpaque.NewBlock()
	oResVals, _ := o0.AddMemOp(goir.OpIfaceCall, fbOpaque.InitMem(), 0, slotGet, 0, []goir.TypeID{tInt}, fbOpaque.Param(0))
	o0.Set(goir.Ret(oResVals[0].ID()))
	pkg.AddFunc(fbOpaque)

	pkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "main.callPtr", IsRoot: true, IfaceCallSlots: []string{"Get()(int)"}},
				{Sym: "main.callVal", IsRoot: true, IfaceCallSlots: []string{"Get()(int)"}},
				{Sym: "main.callOpaque", IsRoot: true, IfaceCallSlots: []string{"Get()(int)"}},
				{Sym: "(main.Box).Get"},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Get()(int)", ConcreteMethod: "(main.Box).Get"},
			},
		},
	}, ipa.PlanOptions{EntryID: "main"})

	wp := pkg.Derive()
	if err := devirtualize.Run(wp, facts, devirtualize.Options{}); err != nil {
		t.Fatalf("devirtualize.Run: %v", err)
	}
	if err := wp.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	checkOps := func(fnName string) (hasCall, hasIfaceCall, hasNilCheck, hasLoad bool) {
		fn := wp.Func(fnName)
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op() {
				case goir.OpCall:
					if v.SymName() == "(main.Box).Get" {
						hasCall = true
					}
				case goir.OpIfaceCall:
					hasIfaceCall = true
				case goir.OpNilCheck:
					hasNilCheck = true
				case goir.OpLoad:
					hasLoad = true
				}
			}
		}
		return
	}

	if hasCall, hasIface, hasNil, hasLoad := checkOps("main.callPtr"); !hasCall || hasIface || !hasNil || !hasLoad {
		t.Fatalf("main.callPtr: call=%v iface=%v nilcheck=%v load=%v, want call+nilcheck+load", hasCall, hasIface, hasNil, hasLoad)
	}
	if hasCall, hasIface, hasNil, hasLoad := checkOps("main.callVal"); !hasCall || hasIface || hasNil || hasLoad {
		t.Fatalf("main.callVal: call=%v iface=%v nilcheck=%v load=%v, want direct call without nilcheck/load", hasCall, hasIface, hasNil, hasLoad)
	}
	if hasCall, hasIface, _, _ := checkOps("main.callOpaque"); hasCall || !hasIface {
		t.Fatalf("main.callOpaque: call=%v iface=%v, want unguarded direct-iface RTA mono declined", hasCall, hasIface)
	}
}

package devirtualize_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
)

// TestDevirtualizeValueRecvEmitsNilCheckBeforeUnbox verifies that when an
// interface call is devirtualized to a value-receiver method (which may be
// reached via a typed (*T)(nil) interface value), emitUnboxReceiver emits an
// explicit OpNilCheck on the interface data pointer before OpLoad.
func TestDevirtualizeValueRecvEmitsNilCheckBeforeUnbox(t *testing.T) {
	p := goir.NewPackage("example.com/valdevirt", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	st := p.AddStructType("example.com/valdevirt.Box", []goir.FieldDesc{
		{Name: "N", PkgPath: "example.com/valdevirt", TypeID: i64},
	})
	ifaceT := p.AddInterfaceType("example.com/valdevirt.Getter", nil)
	slot := p.AddSymbol("Get()int64")

	// Value-receiver method (example.com/valdevirt.Box).Get
	mSig := p.AddFuncType([]goir.TypeID{st}, []goir.TypeID{i64}, directive.CallConvGo, false)
	mSym := "(example.com/valdevirt.Box).Get"
	mfb := p.NewFuncBuilder(mSym, mSig)
	mb0 := mfb.NewBlock()
	field := mb0.AddConstInt(i64, 7)
	mb0.Set(goir.Ret(field.ID()))
	p.AddFunc(mfb)

	// Caller invoking iface.Get()
	cSig := p.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/valdevirt.Call", cSig)
	cb0 := cfb.NewBlock()
	res, _ := cb0.AddMemOp(goir.OpIfaceCall, cfb.InitMem(), 0, slot, 0, []goir.TypeID{i64}, cfb.Param(0))
	cb0.Set(goir.Ret(res[0].ID()))
	p.AddFunc(cfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/valdevirt",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/valdevirt.Call", IsRoot: true, IfaceCallSlots: []string{"Get()int64"}},
				{Sym: mSym},
			},
			BoxedImpls: []goir.IfaceImpl{{SlotKey: "Get()int64", ConcreteMethod: mSym}},
		},
	}, ipa.PlanOptions{EntryID: "example.com/valdevirt"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{}); err != nil {
		t.Fatalf("devirtualize.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	fn := work.Func("example.com/valdevirt.Call")
	var sawNilCheck, sawLoad, nilCheckBeforeLoad bool
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpNilCheck:
				sawNilCheck = true
			case goir.OpLoad:
				if sawNilCheck {
					nilCheckBeforeLoad = true
				}
				sawLoad = true
			}
		}
	}
	if !sawNilCheck || !sawLoad || !nilCheckBeforeLoad {
		t.Fatalf("expected OpNilCheck before OpLoad in devirtualized value-receiver unbox (nilCheck=%v, load=%v, ordered=%v)\n%s",
			sawNilCheck, sawLoad, nilCheckBeforeLoad, fn.String())
	}
}

func TestDevirtualizeProvenNonNilMakeIfaceSkipsNilCheck(t *testing.T) {
	p := goir.NewPackage("example.com/nonnil", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	ifaceT := p.AddInterfaceType("example.com/nonnil.R", nil)

	mSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("(*example.com/nonnil.A).Get", mSig)
	symSlot := p.AddSymbol("R.Get")

	// Concrete OpMakeIface -> proven non-nil, skips OpNilCheck.
	cSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/nonnil.FromMakeIface", cSig)
	b0 := fb.NewBlock()
	ifc, m1 := b0.AddMemOp(goir.OpMakeIface, fb.InitMem(), 0, 0, ptrI64, []goir.TypeID{ifaceT}, fb.Param(0))
	res, _ := b0.AddMemOp(goir.OpIfaceCall, m1.ID(), 0, symSlot, 0, []goir.TypeID{i64}, ifc[0].ID())
	b0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(fb)

	// Interface-to-interface OpMakeIface -> not proven non-nil, keeps OpNilCheck.
	i2iSig := p.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/nonnil.FromI2I", i2iSig)
	b2 := fb2.NewBlock()
	ifc2, m2 := b2.AddMemOp(goir.OpMakeIface, fb2.InitMem(), 0, 0, ifaceT, []goir.TypeID{ifaceT}, fb2.Param(0))
	res2, _ := b2.AddMemOp(goir.OpIfaceCall, m2.ID(), 0, symSlot, 0, []goir.TypeID{i64}, ifc2[0].ID())
	b2.Set(goir.Ret(res2[0].ID()))
	_ = p.AddFunc(fb2)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/nonnil",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/nonnil.FromMakeIface", IsRoot: true, IfaceCallSlots: []string{"R.Get"}},
			{Sym: "example.com/nonnil.FromI2I", IsRoot: true, IfaceCallSlots: []string{"R.Get"}},
			{Sym: "(*example.com/nonnil.A).Get"},
		},
		BoxedImpls: []goir.IfaceImpl{{SlotKey: "R.Get", ConcreteMethod: "(*example.com/nonnil.A).Get"}},
	}}, ipa.PlanOptions{EntryID: "example.com/nonnil"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	if d1 := work.Func("example.com/nonnil.FromMakeIface").String(); strings.Contains(d1, "NilCheck") || strings.Contains(d1, "IfaceCall") {
		t.Fatalf("concrete OpMakeIface should skip NilCheck:\n%s", d1)
	}
	if d2 := work.Func("example.com/nonnil.FromI2I").String(); !strings.Contains(d2, "NilCheck") || !strings.Contains(d2, "IfaceType") {
		t.Fatalf("interface-to-interface OpMakeIface must emit NilCheck:\n%s", d2)
	}
}

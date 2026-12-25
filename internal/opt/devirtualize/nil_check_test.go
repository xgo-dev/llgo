package devirtualize_test

import (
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

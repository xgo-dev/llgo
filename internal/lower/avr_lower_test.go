package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestAVRUnsafeLenCheckCapsAt16BitAddressSpace(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("main", 4, 2)
	tByte := pkg.AddBasicType(goir.TypeUint8)
	tPtrByte := pkg.AddPointerType(tByte)
	tInt := pkg.AddBasicType(goir.TypeInt)
	tStr := pkg.AddBasicType(goir.TypeString)

	sig := pkg.AddFuncType([]goir.TypeID{tPtrByte, tInt}, []goir.TypeID{tStr}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("main.makeStr", sig)
	b0 := fb.NewBlock()
	sym := pkg.InternSymbol("unsafe.String")
	res, _ := b0.AddMemOp(goir.OpIntrinsic, fb.InitMem(), 0, sym, 0, []goir.TypeID{tStr}, fb.Param(0), fb.Param(1))
	b0.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("main.makeStr")
	if fn == nil {
		t.Fatal("missing main.makeStr")
	}
	foundLimit := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpConstInt && v.AuxInt == 65536 {
				foundLimit = true
			}
		}
	}
	if !foundLimit {
		t.Fatal("AVR unsafe.String len check must bound address span against 16-bit limit (65536)")
	}
}

func TestAVRVariadicPromotesSubIntToI16AndKeepsF32(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("main", 4, 2)
	tI8 := pkg.AddBasicType(goir.TypeInt8)
	tU8 := pkg.AddBasicType(goir.TypeUint8)
	tI16 := pkg.AddBasicType(goir.TypeInt16)
	tF32 := pkg.AddBasicType(goir.TypeFloat32)

	cSig := pkg.AddFuncType([]goir.TypeID{tI16}, nil, directive.CallConvCdecl, true)
	pkg.NewFunc("C.avr_var", cSig)

	sig := pkg.AddFuncType([]goir.TypeID{tI16, tI8, tU8, tF32}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("main.callVar", sig)
	b0 := fb.NewBlock()
	sym := pkg.InternSymbol("C.avr_var")
	_, _ = b0.AddMemOp(goir.OpForeignCall, fb.InitMem(), 2, sym, 0, nil, fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3))
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("main.callVar")
	if fn == nil {
		t.Fatal("missing main.callVar")
	}
	var callV *lir.Value
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "avr_var" {
				callV = v
			}
			if v.Op == lir.OpFPExt {
				t.Fatal("AVR variadic float32 must not promote to double (OpFPExt)")
			}
		}
	}
	if callV == nil || callV.NumArgs() != 4 {
		t.Fatalf("expected 4-arg call to avr_var, got %v", callV)
	}
	for idx, wantKind := range []lir.PhysKind{lir.PhysI16, lir.PhysI16, lir.PhysI16, lir.PhysF32} {
		if got := callV.Arg(idx).Type().Kind(); got != wantKind {
			t.Errorf("avr_var arg[%d] kind = %v, want %v", idx, got, wantKind)
		}
	}
	_ = ssa.NoValue
}

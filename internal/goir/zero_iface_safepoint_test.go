package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestIsLocalSafepointZeroSizedMakeIface(t *testing.T) {
	pkg := goir.NewPackage("example.com/zsafepoint", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	emptyT := pkg.AddStructType("", nil)
	zeroArrT := pkg.AddArrayType(i64, 0)
	namedEmptyT := pkg.AddStructType("example.com/zsafepoint.Empty", nil)
	anyT := pkg.AddInterfaceType("", nil)
	mSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	nonEmptyIfaceT := pkg.AddInterfaceType("example.com/zsafepoint.Doer", []goir.MethodDesc{
		{Name: "Do", PkgPath: "example.com/zsafepoint", SigID: mSig},
	})

	sigAny := pkg.AddFuncType(nil, []goir.TypeID{anyT}, directive.CallConvGo, false)
	fbEmpty := pkg.NewFuncBuilder("example.com/zsafepoint.BoxEmpty", sigAny)
	b0 := fbEmpty.NewBlock()
	z0 := b0.AddOp(goir.OpConstZero, emptyT, ssa.NoValue, 0, 0, 0)
	r0, _ := b0.AddMemOp(goir.OpMakeIface, fbEmpty.InitMem(), 0, 0, emptyT, []goir.TypeID{anyT}, z0.ID())
	emptyBoxID := r0[0].ArgID(0)
	b0.Set(goir.Ret(r0[0].ID()))
	pkg.AddFunc(fbEmpty)

	fbArr := pkg.NewFuncBuilder("example.com/zsafepoint.BoxZeroArr", sigAny)
	ba := fbArr.NewBlock()
	za := ba.AddOp(goir.OpConstZero, zeroArrT, ssa.NoValue, 0, 0, 0)
	ra, _ := ba.AddMemOp(goir.OpMakeIface, fbArr.InitMem(), 0, 0, zeroArrT, []goir.TypeID{anyT}, za.ID())
	arrBoxID := ra[0].ArgID(0)
	ba.Set(goir.Ret(ra[0].ID()))
	pkg.AddFunc(fbArr)

	sigDoer := pkg.AddFuncType(nil, []goir.TypeID{nonEmptyIfaceT}, directive.CallConvGo, false)
	fbNamed := pkg.NewFuncBuilder("example.com/zsafepoint.BoxNamedEmpty", sigDoer)
	bn := fbNamed.NewBlock()
	zn := bn.AddOp(goir.OpConstZero, namedEmptyT, ssa.NoValue, 0, 0, 0)
	rn, _ := bn.AddMemOp(goir.OpMakeIface, fbNamed.InitMem(), 0, 0, namedEmptyT, []goir.TypeID{nonEmptyIfaceT}, zn.ID())
	namedBoxID := rn[0].ArgID(0)
	bn.Set(goir.Ret(rn[0].ID()))
	pkg.AddFunc(fbNamed)

	sigInt := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	fbInt := pkg.NewFuncBuilder("example.com/zsafepoint.BoxInt", sigInt)
	bi := fbInt.NewBlock()
	ri, _ := bi.AddMemOp(goir.OpMakeIface, fbInt.InitMem(), 0, 0, i64, []goir.TypeID{anyT}, fbInt.Param(0))
	intBoxID := ri[0].ArgID(0)
	bi.Set(goir.Ret(ri[0].ID()))
	pkg.AddFunc(fbInt)

	sigI2I := pkg.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{nonEmptyIfaceT}, directive.CallConvGo, false)
	fbI2I := pkg.NewFuncBuilder("example.com/zsafepoint.AnyToDoer", sigI2I)
	b2 := fbI2I.NewBlock()
	r2, _ := b2.AddMemOp(goir.OpMakeIface, fbI2I.InitMem(), 0, 0, anyT, []goir.TypeID{nonEmptyIfaceT}, fbI2I.Param(0))
	i2iBoxID := r2[0].ArgID(0)
	b2.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fbI2I)

	// Zero-sized OpMakeIface with AuxType==0 falls back to Arg(0).Type().
	fbNoAux := pkg.NewFuncBuilder("example.com/zsafepoint.BoxEmptyNoAux", sigAny)
	bna := fbNoAux.NewBlock()
	zna := bna.AddOp(goir.OpConstZero, emptyT, ssa.NoValue, 0, 0, 0)
	rna, _ := bna.AddMemOp(goir.OpMakeIface, fbNoAux.InitMem(), 0, 0, 0, []goir.TypeID{anyT}, zna.ID())
	noAuxBoxID := rna[0].ArgID(0)
	bna.Set(goir.Ret(rna[0].ID()))
	pkg.AddFunc(fbNoAux)

	pkg.Freeze()

	if goir.IsLocalSafepointValue(pkg.Func("example.com/zsafepoint.BoxEmpty").Value(emptyBoxID)) {
		t.Fatal("zero-sized struct{} OpMakeIface must NOT be a local safepoint")
	}
	if goir.IsLocalSafepointValue(pkg.Func("example.com/zsafepoint.BoxEmptyNoAux").Value(noAuxBoxID)) {
		t.Fatal("zero-sized struct{} OpMakeIface (AuxType==0) must NOT be a local safepoint")
	}
	if goir.IsLocalSafepointValue(pkg.Func("example.com/zsafepoint.BoxZeroArr").Value(arrBoxID)) {
		t.Fatal("zero-sized [0]int64 OpMakeIface must NOT be a local safepoint")
	}
	if goir.IsLocalSafepointValue(pkg.Func("example.com/zsafepoint.BoxNamedEmpty").Value(namedBoxID)) {
		t.Fatal("zero-sized Empty{} -> Doer OpMakeIface must NOT be a local safepoint")
	}
	if !goir.IsLocalSafepointValue(pkg.Func("example.com/zsafepoint.BoxInt").Value(intBoxID)) {
		t.Fatal("non-zero int64 OpMakeIface must remain a local safepoint")
	}
	if !goir.IsLocalSafepointValue(pkg.Func("example.com/zsafepoint.AnyToDoer").Value(i2iBoxID)) {
		t.Fatal("non-empty I2I OpMakeIface must remain a local safepoint")
	}

	raw := goir.ComputeSummary(pkg)
	bySym := make(map[string]goir.FuncSummary, len(raw.Funcs))
	for _, fs := range raw.Funcs {
		bySym[fs.Sym] = fs
	}
	for _, sym := range []string{
		"example.com/zsafepoint.BoxEmpty",
		"example.com/zsafepoint.BoxZeroArr",
		"example.com/zsafepoint.BoxNamedEmpty",
	} {
		fs := bySym[sym]
		if fs.LocalSafepoint {
			t.Fatalf("%s summary must have LocalSafepoint=false", sym)
		}
		if fs.RuntimeInit&goir.UsesAlloc != 0 {
			t.Fatalf("%s summary must not set UsesAlloc", sym)
		}
	}
	if !bySym["example.com/zsafepoint.BoxInt"].LocalSafepoint {
		t.Fatal("BoxInt summary must have LocalSafepoint=true")
	}
}

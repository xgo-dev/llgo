package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildGoIRFromSource(t *testing.T, pkgPath, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Config.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg
}

func TestSummaryReflectMetadataVsLookupAndSlotKeys(t *testing.T) {
	// 1. Calling Type.NumMethod() sets Level 1 UsesMethodMetadata, NOT Level 2 UsesReflect.
	pkgMeta := goir.NewPackage("example.com/meta", 8, 8)
	intT := pkgMeta.AddBasicType(goir.TypeInt)
	nmSig := pkgMeta.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	typeIface := pkgMeta.AddInterfaceType("reflect.Type", []goir.MethodDesc{
		{Name: "NumMethod", SigID: nmSig},
		{Name: "String", SigID: pkgMeta.AddFuncType(nil, []goir.TypeID{pkgMeta.AddBasicType(goir.TypeString)}, directive.CallConvGo, false)},
	})
	fnSig := pkgMeta.AddFuncType([]goir.TypeID{typeIface}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb := pkgMeta.NewFuncBuilder("example.com/meta.Count", fnSig)
	b0 := fb.NewBlock()
	res, _ := b0.AddMemOp(goir.OpIfaceCall, fb.InitMem(), 0, pkgMeta.InternSymbol("NumMethod()(int)"), 0, []goir.TypeID{intT}, fb.Param(0))
	b0.Set(goir.Ret(res[0].ID()))
	pkgMeta.AddFunc(fb)

	// Direct call to (reflect.Value).NumMethod also sets UsesMethodMetadata only.
	valT := pkgMeta.DeclareNamedType("reflect.Value")
	pkgMeta.CompleteStructType(valT, nil)
	fnValSig := pkgMeta.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fbVal := pkgMeta.NewFuncBuilder("example.com/meta.CountVal", fnValSig)
	vb0 := fbVal.NewBlock()
	vres, _ := vb0.AddCall(fbVal.InitMem(), pkgMeta.InternSymbol("(reflect.Value).NumMethod"), []goir.TypeID{intT}, fbVal.Param(0))
	vb0.Set(goir.Ret(vres[0].ID()))
	pkgMeta.AddFunc(fbVal)

	// Internal reflect helper calling (reflect.Value).NumMethod must NOT trigger UsesMethodMetadata.
	fbInt := pkgMeta.NewFuncBuilder("reflect.packIfaceValueIntoEmptyIface", fnValSig)
	ib0 := fbInt.NewBlock()
	ires, _ := ib0.AddCall(fbInt.InitMem(), pkgMeta.InternSymbol("(reflect.Value).NumMethod"), []goir.TypeID{intT}, fbInt.Param(0))
	ib0.Set(goir.Ret(ires[0].ID()))
	pkgMeta.AddFunc(fbInt)

	// MethodByName sets Level 2 UsesReflect.
	fbLookup := pkgMeta.NewFuncBuilder("example.com/meta.Lookup", fnValSig)
	lb0 := fbLookup.NewBlock()
	lres, _ := lb0.AddCall(fbLookup.InitMem(), pkgMeta.InternSymbol("(reflect.Value).MethodByName"), []goir.TypeID{intT}, fbLookup.Param(0))
	lb0.Set(goir.Ret(lres[0].ID()))
	pkgMeta.AddFunc(fbLookup)

	sum := goir.ComputeSummary(pkgMeta)
	bySym := make(map[string]goir.FuncSummary, len(sum.Funcs))
	for _, fs := range sum.Funcs {
		bySym[fs.Sym] = fs
	}
	if !bySym["example.com/meta.Count"].UsesMethodMetadata || bySym["example.com/meta.Count"].UsesReflect {
		t.Fatalf("Count caps = %+v, want UsesMethodMetadata=true UsesReflect=false", bySym["example.com/meta.Count"].ReachUses)
	}
	if !bySym["example.com/meta.CountVal"].UsesMethodMetadata || bySym["example.com/meta.CountVal"].UsesReflect {
		t.Fatalf("CountVal caps = %+v, want UsesMethodMetadata=true UsesReflect=false", bySym["example.com/meta.CountVal"].ReachUses)
	}
	if bySym["reflect.packIfaceValueIntoEmptyIface"].UsesMethodMetadata {
		t.Fatal("internal reflect helper must NOT set UsesMethodMetadata")
	}
	if !bySym["example.com/meta.Lookup"].UsesReflect {
		t.Fatal("MethodByName must set Level 2 UsesReflect=true")
	}
}

func TestSummaryReflectValueAliasLookupSlot(t *testing.T) {
	pkg := goir.NewPackage("example.com/refalias", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	valT := pkg.DeclareNamedType("reflect.Value")
	pkg.CompleteStructType(valT, nil)
	seqT := pkg.DeclareNamedType("iter.Seq[reflect.Value]")
	pkg.CompleteStructType(seqT, nil)

	mSig := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{valT}, directive.CallConvGo, false)
	mbnSig := pkg.AddFuncType([]goir.TypeID{strT}, []goir.TypeID{valT}, directive.CallConvGo, false)
	msSig := pkg.AddFuncType(nil, []goir.TypeID{seqT}, directive.CallConvGo, false)
	otherSig := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{intT}, directive.CallConvGo, false)

	lookupIface := pkg.AddInterfaceType("example.com/refalias.lookup", []goir.MethodDesc{
		{Name: "Method", SigID: mSig},
		{Name: "MethodByName", SigID: mbnSig},
		{Name: "Methods", SigID: msSig},
	})
	otherIface := pkg.AddInterfaceType("example.com/refalias.other", []goir.MethodDesc{
		{Name: "Method", SigID: otherSig},
	})

	addIfaceCaller := func(sym string, ifc goir.TypeID, slot string, argTs []goir.TypeID, resT goir.TypeID) {
		params := append([]goir.TypeID{ifc}, argTs...)
		fb := pkg.NewFuncBuilder(sym, pkg.AddFuncType(params, []goir.TypeID{resT}, directive.CallConvGo, false))
		b := fb.NewBlock()
		args := make([]ssa.ValueID, len(params))
		for i := range params {
			args[i] = fb.Param(i)
		}
		res, _ := b.AddMemOp(goir.OpIfaceCall, fb.InitMem(), 0, pkg.InternSymbol(slot), 0, []goir.TypeID{resT}, args...)
		b.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	addIfaceCaller("example.com/refalias.CallMethod", lookupIface, "Method(int)(reflect.Value)", []goir.TypeID{intT}, valT)
	addIfaceCaller("example.com/refalias.CallMethodByName", lookupIface, "MethodByName(string)(reflect.Value)", []goir.TypeID{strT}, valT)
	addIfaceCaller("example.com/refalias.CallMethods", lookupIface, "Methods()(iter.Seq[reflect.Value])", nil, seqT)
	addIfaceCaller("example.com/refalias.CallOther", otherIface, "Method(int)(int)", []goir.TypeID{intT}, intT)

	sum := goir.ComputeSummary(pkg)
	bySym := make(map[string]goir.FuncSummary, len(sum.Funcs))
	for _, fs := range sum.Funcs {
		bySym[fs.Sym] = fs
	}
	for _, sym := range []string{
		"example.com/refalias.CallMethod",
		"example.com/refalias.CallMethodByName",
		"example.com/refalias.CallMethods",
	} {
		if !bySym[sym].UsesReflect {
			t.Fatalf("%s must set UsesReflect=true for reflect.Value interface lookup slot", sym)
		}
	}
	if bySym["example.com/refalias.CallOther"].UsesReflect {
		t.Fatal("non-reflect Method(int)(int) interface call must NOT set UsesReflect")
	}
}

func TestCanonicalFuncSigKeyAndStaticCompositeInit(t *testing.T) {
	const src = `package statics

type Pair struct {
	A int64
	B [2]int32
	S string
	P *int64
}

var targetVal int64 = 77

var ComplexGlobal = Pair{
	A: 11,
	B: [2]int32{3, 4},
	S: "hello",
	P: &targetVal,
}

var SliceGlobal = []Pair{
	{A: 1, S: "x"},
	{A: 2, S: "y"},
}

type Callback func(
	[]byte,
	[4]uint8,
	map[string]int,
	<-chan int,
	chan<- int,
	chan int,
	struct {
		X int ` + "`json:\"x\"`" + `
	},
	interface {
		Read([]byte) (int, error)
	},
	...any,
) (int, error)

func TakeCB(cb Callback) int {
	if cb == nil {
		return 0
	}
	return 1
}

func SafeDiv(x int) int { return x / 3 }
func UnsafeDiv(x, y int) int { return x / y }
func SafeShift(x uint, n uint) uint { return x << n }
func SignedShift(x int, n int) int { return x << n }

type Multi interface {
	Alpha(x []byte) (int, error)
	Beta(fn func(int) string)
	hidden() int
}

func CallMulti(m Multi) int {
	_, _ = m.Alpha(nil)
	return m.hidden()
}

func SpawnAndDefer(x int) func() int {
	go func() { _ = x }()
	defer func() { _ = x }()
	escaped := func() int { return x }
	return escaped
}
`
	pkg := buildGoIRFromSource(t, "example.com/statics", src)
	sum := pkg.Summary()
	if sum == nil || sum.Reach == nil || !sum.Reach.InitPure {
		t.Fatalf("expected static composite initializers to stay InitPure=true, got %+v", sum)
	}

	// Verify CanonicalFuncSigKey handles complex Go signatures cleanly.
	takeCB := pkg.Func("example.com/statics.TakeCB")
	if !takeCB.Valid() {
		t.Fatal("missing TakeCB")
	}
	if sigKey := goir.CanonicalFuncSigKey(takeCB.Sig().Param(0)); sigKey == "" {
		t.Fatal("empty CanonicalFuncSigKey for Callback")
	}

	// Verify LocalMayPanic distinction for safe vs unsafe div/shift.
	bySym := make(map[string]goir.FuncSummary, len(sum.Funcs))
	for _, fs := range sum.Funcs {
		bySym[fs.Sym] = fs
	}
	if bySym["example.com/statics.SafeDiv"].LocalMayPanic {
		t.Fatal("SafeDiv (const non-zero divisor) should have LocalMayPanic=false")
	}
	if !bySym["example.com/statics.UnsafeDiv"].LocalMayPanic {
		t.Fatal("UnsafeDiv (variable divisor) should have LocalMayPanic=true")
	}
	if bySym["example.com/statics.SafeShift"].LocalMayPanic {
		t.Fatal("SafeShift (unsigned shift count) should have LocalMayPanic=false")
	}
	if !bySym["example.com/statics.SignedShift"].LocalMayPanic {
		t.Fatal("SignedShift (variable signed shift count) should have LocalMayPanic=true")
	}
	if len(sum.IfaceMethodSets) == 0 {
		t.Fatal("expected multi-method interface CallMulti to populate IfaceMethodSets")
	}
	if sf := bySym["example.com/statics.SpawnAndDefer"]; len(sf.FuncValSigs) != 1 {
		t.Fatalf("SpawnAndDefer FuncValSigs = %v, want 1 escaped closure only", sf.FuncValSigs)
	}
	if slots := goir.IfaceMethodSlots(pkg.Func("example.com/statics.CallMulti").Sig().Param(0)); len(slots) != 3 {
		t.Fatalf("Multi IfaceMethodSlots len = %d, want 3 (%v)", len(slots), slots)
	}
}

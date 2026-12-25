package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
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
	sigKey := goir.CanonicalFuncSigKey(takeCB.Sig().Param(0))
	if sigKey == "" {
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
}

func TestStaticInitAllPrimitivesAndArchAndSummaryHelpers(t *testing.T) {
	const src = `package rich

type Node struct {
	Next *Node
	Tag  string
}

type Box struct {
	B   bool
	I8  int8
	U8  uint8
	I16 int16
	U16 uint16
	I32 int32
	U32 uint32
	I64 int64
	U64 uint64
	I   int
	U   uint
	UP  uintptr
	F32 float32
	F64 float64
	C64 complex64
	C128 complex128
	S   string
	Empty string
	P   *Node
	Sl  []int32
	NilSl []int32
	NilM map[string]int
	NilC chan int
	NilF func()
	NilA any
	Arr [4]int16
}

var FullStatic = Box{
	B:    true,
	I8:   -7,
	U8:   200,
	I16:  -300,
	U16:  60000,
	I32:  -70000,
	U32:  70000,
	I64:  -9000000000,
	U64:  9000000000,
	I:    -42,
	U:    42,
	UP:   0x1000,
	F32:  1.5,
	F64:  2.25,
	C64:  complex(float32(1), float32(2)),
	C128: complex(3, 4),
	S:    "non-empty",
	Empty: "",
	P:    &Node{Tag: "nested"},
	Sl:   []int32{0: 10, 2: 30},
	NilSl: nil,
	NilM:  nil,
	NilC:  nil,
	NilF:  nil,
	NilA:  nil,
	Arr:   [4]int16{1: 11, 3: 33},
}

var TopNilSlice []int = nil
var TopStr = "top"
var KeyedSlice = []string{0: "a", 2: "c"}

type Multi interface {
	Alpha(x []byte, m map[string]int, ch <-chan int, out chan<- int, bi chan int) (int, error)
	Beta(fn func(int) string, s struct{ F int ` + "`k:\"v\"`" + ` }, n *Node, a [2]byte, e any)
	hidden() int
}

type Impl struct{ V int }
func (Impl) Alpha([]byte, map[string]int, <-chan int, chan<- int, chan int) (int, error) { return 0, nil }
func (Impl) Beta(func(int) string, struct{ F int ` + "`k:\"v\"`" + ` }, *Node, [2]byte, any) {}
func (Impl) hidden() int { return 1 }

func CallMulti(m Multi) int {
	_, _ = m.Alpha(nil, nil, nil, nil, nil)
	return m.hidden()
}

func SpawnAndDefer(x int) func() int {
	go func() { _ = x }()
	defer func() { _ = x }()
	escaped := func() int { return x }
	return escaped
}

func PanicPredicates(
	mInt map[int]int,
	mAny map[any]int,
	a, b any,
	s []byte,
	ch chan int,
	n int,
	i8 int8,
) (int, bool) {
	_ = mInt[1]
	delete(mInt, 1)
	_ = mAny[a]
	delete(mAny, a)
	_ = a == b
	_ = make([]int, 2, 4)
	_ = make([]int, n, n)
	_ = make(map[int]int, 4)
	_ = make(map[int]int, n)
	_ = append(s, 1)
	_ = [4]byte(s)
	_ = [0]byte(s)
	_ = (*[4]byte)(s)
	_, ok := a.(int)
	_ = a.(Multi)
	_ = i8 / 2
	_ = i8 << 1
	close(ch)
	return int(i8), ok
}

func BoxImpl() any {
	return Impl{V: 3}
}
`
	// Test both 64-bit (darwin/arm64) and 32-bit (linux/386) targets so 32-bit
	// static-init putWord and layout paths are also exercised.
	for _, arch := range [][2]string{{"darwin", "arm64"}, {"linux", "386"}} {
		spec, err := target.Resolve(arch[0], arch[1], "")
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "rich.go", src, 0)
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
		tpkg, err := (&types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}).
			Check(fset, "example.com/rich", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
		if err != nil {
			t.Fatalf("Check(%s/%s): %v", arch[0], arch[1], err)
		}
		pkg, err := goir.BuildPackage(goir.BuildConfig{
			Dirs: []*directive.FileDirectives{fd}, GOOS: spec.GOOS, GOARCH: spec.GOARCH,
			Scope: directive.ScopeUser, GoWordSize: spec.WordSize(), PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, []*ast.File{file}, info)
		if err != nil {
			t.Fatalf("BuildPackage(%s/%s): %v", arch[0], arch[1], err)
		}
		sum := pkg.Summary()
		if sum == nil || sum.Reach == nil || !sum.Reach.InitPure {
			t.Fatalf("%s/%s: expected FullStatic + KeyedSlice to fold statically (InitPure=true)", arch[0], arch[1])
		}
		if len(sum.IfaceMethodSets) == 0 {
			t.Fatalf("%s/%s: expected multi-method interface CallMulti to populate IfaceMethodSets", arch[0], arch[1])
		}
		// Verify SpawnAndDefer filters out non-escaping go/defer closures while keeping escaped closure.
		sf, ok := sum.Func("example.com/rich.SpawnAndDefer")
		if !ok {
			t.Fatalf("%s/%s: missing SpawnAndDefer summary", arch[0], arch[1])
		}
		if len(sf.FuncValSigs) != 1 {
			t.Fatalf("%s/%s: SpawnAndDefer FuncValSigs = %v, want 1 escaped closure only", arch[0], arch[1], sf.FuncValSigs)
		}
		// Verify IfaceMethodSlots and IfaceCallSlotKey directly.
		callMulti := pkg.Func("example.com/rich.CallMulti")
		if slots := goir.IfaceMethodSlots(callMulti.Sig().Param(0)); len(slots) != 3 {
			t.Fatalf("%s/%s: Multi IfaceMethodSlots len = %d, want 3 (%v)", arch[0], arch[1], len(slots), slots)
		}
	}
}

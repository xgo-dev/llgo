package types

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestNilSafeStdlibTypeAndObjectHandles(t *testing.T) {
	var pkg Package

	// Missing/nil inputs return nil, and all getter methods remain nil-receiver safe.
	if h := pkg.Type(nil); h != nil {
		t.Fatalf("pkg.Type(nil) = %v, want nil", h)
	}
	if pkg.Type(nil).HasHostLayout() || pkg.Type(nil).IsNativeFunc() || pkg.Type(nil).GoType() != nil {
		t.Fatal("nil *Type methods must be safe and return zero values")
	}
	if off, ok := pkg.Type(nil).FieldOffset(0); ok || off != 0 {
		t.Fatalf("pkg.Type(nil).FieldOffset(0) = (%d, %v), want (0, false)", off, ok)
	}
	if oh := pkg.Object(nil); oh != nil {
		t.Fatalf("pkg.Object(nil) = %v, want nil", oh)
	}
	if oh := pkg.Object(nil); oh.Name() != "" || oh.GoObject() != nil || oh.Type() != nil || oh.IsTLS() {
		t.Fatal("nil *Object methods must be safe and return zero values without panicking")
	}

	// Valid unregistered stdlib Type & Object preserve GoType() and Object.Type().
	intType := gotypes.Typ[gotypes.Int]
	h := pkg.Type(intType)
	if h == nil || h.GoType() != intType || h.HasHostLayout() || h.IsNativeFunc() {
		t.Fatalf("unexpected Type handle for stdlib int: %+v", h)
	}
	if off, ok := h.FieldOffset(0); ok || off != 0 {
		t.Fatalf("non-struct FieldOffset(0) = (%d, %v), want (0, false)", off, ok)
	}

	// Valid struct Type with LayoutInfo reports exact offsets (including 0) with ok == true.
	st := gotypes.NewStruct([]*gotypes.Var{
		gotypes.NewField(0, nil, "a", intType, false),
		gotypes.NewField(0, nil, "b", intType, false),
	}, nil)
	pkg.typesMap = map[gotypes.Type]*Type{
		st: {
			raw:        st,
			hostLayout: true,
			layout:     LayoutInfo{Size: 16, Align: 8, HostLayout: true, FieldOffsets: []int64{0, 8}},
			pkg:        &pkg,
		},
	}
	if off, ok := pkg.Type(st).FieldOffset(0); !ok || off != 0 {
		t.Fatalf("struct FieldOffset(0) = (%d, %v), want (0, true)", off, ok)
	}
	if off, ok := pkg.Type(st).FieldOffset(1); !ok || off != 8 {
		t.Fatalf("struct FieldOffset(1) = (%d, %v), want (8, true)", off, ok)
	}
	if off, ok := pkg.Type(st).FieldOffset(2); ok || off != 0 {
		t.Fatalf("out-of-range FieldOffset(2) = (%d, %v), want (0, false)", off, ok)
	}
	// Mutating the returned LayoutInfo.FieldOffsets slice or overwriting *pkg.Type(st)
	// must not corrupt the frozen Package type map.
	li := pkg.Type(st).Layout()
	li.FieldOffsets[1] = 999
	*pkg.Type(st) = *pkg.Type(intType)
	if off, ok := pkg.Type(st).FieldOffset(1); !ok || off != 8 {
		t.Fatalf("mutating Layout()/Type handle corrupted frozen Type: got (%d, %v), want (8, true)", off, ok)
	}
	if !pkg.Type(st).HasHostLayout() {
		t.Fatal("overwriting *pkg.Type(st) corrupted frozen Package typesMap")
	}

	varObj := gotypes.NewVar(0, nil, "x", intType)
	oh := pkg.Object(varObj)
	if oh == nil || oh.GoObject() != varObj || oh.Name() != "x" || oh.IsTLS() || oh.IsGLS() || oh.IsNonBlocking() {
		t.Fatalf("unexpected Object handle for stdlib var: %+v", oh)
	}
	if oh.Type() == nil || oh.Type().GoType() != intType {
		t.Fatalf("unregistered valid *gotypes.Var must preserve its stdlib Type(): got %+v", oh.Type())
	}
	if _, ok := oh.LinkSpec(); ok {
		t.Fatal("expected LinkSpec() ok == false for plain stdlib var")
	}

	// Registered Object handles must isolate BOTH *obj.Type() and LinkSpec().LLVMIntrinsic.ImmArgIdx,
	// and Package.ExportData()/Diagnostics() must isolate backing slices from caller mutation.
	regFnObj := gotypes.NewFunc(0, nil, "fshl", gotypes.NewSignatureType(nil, nil, nil, nil, nil, false))
	pkg.objectsMap = map[gotypes.Object]*Object{
		regFnObj: {
			raw: regFnObj,
			typ: &Type{
				raw:        st,
				hostLayout: true,
				layout:     LayoutInfo{Size: 16, Align: 8, HostLayout: true, FieldOffsets: []int64{0, 8}},
				pkg:        &pkg,
			},
			hasLink: true,
			link: LinkSpec{
				Origin:    directive.LinkOriginLLVM,
				TargetSym: "llvm.fshl.i32",
				LLVMIntrinsic: &directive.LLVMIntrinsicSpec{
					FullName:  "llvm.fshl.i32",
					BaseName:  "llvm.fshl",
					ImmArgIdx: []int{2},
				},
			},
		},
	}
	pkg.exportData = []byte{0xAA, 0xBB}
	pkg.diags = []diag.Diagnostic{{Code: "LLGO0101", Message: "original"}}

	*pkg.Object(regFnObj).Type() = Type{}
	if got := pkg.Object(regFnObj).Type(); got == nil || got.GoType() != st || !got.HasHostLayout() {
		t.Fatalf("overwriting *pkg.Object(obj).Type() corrupted frozen Object: got %+v", got)
	}

	ls, ok := pkg.Object(regFnObj).LinkSpec()
	if !ok || ls.LLVMIntrinsic == nil || len(ls.LLVMIntrinsic.ImmArgIdx) != 1 || ls.LLVMIntrinsic.ImmArgIdx[0] != 2 {
		t.Fatalf("unexpected LinkSpec: %+v ok=%v", ls, ok)
	}
	ls.LLVMIntrinsic.FullName = "corrupted"
	ls.LLVMIntrinsic.ImmArgIdx[0] = 99
	ls2, ok := pkg.Object(regFnObj).LinkSpec()
	if !ok || ls2.LLVMIntrinsic.FullName != "llvm.fshl.i32" || ls2.LLVMIntrinsic.ImmArgIdx[0] != 2 {
		t.Fatalf("mutating LinkSpec().LLVMIntrinsic corrupted frozen Object: got %+v", ls2.LLVMIntrinsic)
	}

	ed := pkg.ExportData()
	ed[0] = 0x00
	if pkg.ExportData()[0] != 0xAA {
		t.Fatalf("mutating ExportData() corrupted frozen Package: got %#x", pkg.ExportData()[0])
	}
	ds := pkg.Diagnostics()
	ds[0].Message = "hacked"
	if pkg.Diagnostics()[0].Message != "original" {
		t.Fatalf("mutating Diagnostics() corrupted frozen Package: got %q", pkg.Diagnostics()[0].Message)
	}
}

type mapImporter map[string]*gotypes.Package

func (m mapImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, gotypes.Error{Msg: "package not found: " + path}
}

// buildStdStubImporter builds synthetic in-memory stdlib packages (`structs`,
// `sync/atomic`, and a negative control `my/pkg`) so tests run offline in
// milliseconds with zero external processes across all target architectures.
func buildStdStubImporter(t *testing.T, spec *target.Spec) mapImporter {
	t.Helper()

	checkStub := func(path string, src string) *gotypes.Package {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path+".go", src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse stub %s: %v", path, err)
		}
		cfg := &Config{Target: spec}
		pkg, err := cfg.Check(fset, path, []*ast.File{af}, nil, nil)
		if err != nil {
			t.Fatalf("check stub %s: %v", path, err)
		}
		return pkg.GoPackage()
	}

	structsPkg := checkStub("structs", `package structs
type HostLayout struct {
	_ hostLayout
}
type hostLayout struct{}
`)

	atomicPkg := checkStub("sync/atomic", `package atomic
type noCopy struct{}
type align64 struct{}
type Int64 struct {
	_ noCopy
	_ align64
	v int64
}
type Align64ForTest = align64
`)

	fakePkg := checkStub("my/pkg", `package pkg
type HostLayout struct{}
type align64 struct{}
type FakeInt64 struct {
	_ align64
	v int64
}
`)

	return mapImporter{
		"structs":     structsPkg,
		"sync/atomic": atomicPkg,
		"my/pkg":      fakePkg,
	}
}

func checkFilesForTest(
	t *testing.T,
	spec *target.Spec,
	scope directive.PackageScope,
	imp gotypes.Importer,
	pkgPath string,
	sources map[string]string,
) (*Package, *gotypes.Info, error) {
	t.Helper()
	fset := token.NewFileSet()
	names := make([]string, 0, len(sources))
	for k := range sources {
		names = append(names, k)
	}
	slices.Sort(names)

	files := make([]*ast.File, len(names))
	dirs := make([]*directive.FileDirectives, len(names))
	for i, name := range names {
		af, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files[i] = af
		dirs[i] = directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope)
	}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	cfg := &Config{
		Target:    spec,
		GoVersion: "go1.27",
		Scope:     scope,
		Importer:  imp,
	}
	pkg, err := cfg.Check(fset, pkgPath, files, dirs, info)
	return pkg, info, err
}

func constInt64(t *testing.T, pkg *Package, name string) int64 {
	t.Helper()
	obj := pkg.GoPackage().Scope().Lookup(name)
	if obj == nil {
		t.Fatalf("constant %q not found", name)
	}
	c, ok := obj.(*gotypes.Const)
	if !ok {
		t.Fatalf("object %q is %T, want *gotypes.Const", name, obj)
	}
	v, ok := constant.Int64Val(c.Val())
	if !ok {
		t.Fatalf("constant %q = %v is not int64", name, c.Val())
	}
	return v
}

func hasDiagCode(diags []diag.Diagnostic, code string) bool {
	for _, d := range diags {
		if d.Code == code {
			return true
		}
	}
	return false
}

func TestTargetABILayoutsAcrossArchitectures(t *testing.T) {
	cases := []struct {
		goos, goarch    string
		gcArch          string
		wantWord        int64
		wantPtr         int64
		wantI64Align    int64
		wantHostI64Algn int64
	}{
		{"darwin", "arm64", "arm64", 8, 8, 8, 8},
		{"linux", "amd64", "amd64", 8, 8, 8, 8},
		{"linux", "386", "386", 4, 4, 4, 4},
		{"linux", "arm", "arm", 4, 4, 4, 8},
		{"windows", "386", "386", 4, 4, 4, 8},
		{"wasip1", "wasm", "wasm", 8, 4, 8, 8},
	}

	const src = `package layoutcheck

import (
	"my/pkg"
	"structs"
	"sync/atomic"
	"unsafe"
)

//llgo:cdecl
type CFunc func(int32) int32

type CFuncAlias = CFunc

type FnByte struct {
	F func()
	B byte
}

type CFnByte struct {
	F CFunc
	B byte
}

type ByteI64 struct {
	B byte
	V int64
}

type HostByteI64 struct {
	_ structs.HostLayout
	B byte
	V int64
}

type HLAlias = structs.HostLayout
type HLDef structs.HostLayout
type HLMarker struct {
	_ structs.HostLayout
}

type HostViaAlias struct {
	_ HLAlias
	B byte
	V int64
}

type HostViaDef struct {
	_ HLDef
	B byte
	V int64
}

type HostViaMarker struct {
	_ HLMarker
	B byte
	V int64
}

type HostEmbedded struct {
	HostByteI64
	C byte
}

type NonHostContainingHost struct {
	Inner HostByteI64
	Tag   byte
}

type FakeHost struct {
	_ pkg.HostLayout
	B byte
	V int64
}

type HostGeneric[T any] struct {
	_ structs.HostLayout
	B byte
	V T
}

var GenericInst HostGeneric[int64]

type ByteAtomicInt64 struct {
	B byte
	A atomic.Int64
}

type TrailAlign64 struct {
	I int32
	_ atomic.Align64ForTest
}

type ByteFakeAtomic struct {
	B byte
	A pkg.FakeInt64
}

type TrailZero struct {
	I int32
	Z struct{}
}

const (
	SzFunc       = unsafe.Sizeof((func())(nil))
	AlFunc       = unsafe.Alignof((func())(nil))
	SzCFunc      = unsafe.Sizeof(CFunc(nil))
	AlCFunc      = unsafe.Alignof(CFunc(nil))
	SzCFuncAlias = unsafe.Sizeof(CFuncAlias(nil))
	SzSlice      = unsafe.Sizeof([]int(nil))
	SzString     = unsafe.Sizeof("")
	SzIface      = unsafe.Sizeof((any)(nil))
	SzMap        = unsafe.Sizeof((map[int]int)(nil))
	SzChan       = unsafe.Sizeof((chan int)(nil))

	SzFnByte  = unsafe.Sizeof(FnByte{})
	OffFnB    = unsafe.Offsetof(FnByte{}.B)
	SzCFnByte = unsafe.Sizeof(CFnByte{})
	OffCFnB   = unsafe.Offsetof(CFnByte{}.B)

	SzByteI64     = unsafe.Sizeof(ByteI64{})
	OffByteI64V   = unsafe.Offsetof(ByteI64{}.V)
	SzHostByteI64 = unsafe.Sizeof(HostByteI64{})
	AlHostByteI64 = unsafe.Alignof(HostByteI64{})
	OffHostV      = unsafe.Offsetof(HostByteI64{}.V)

	SzByteAtomic  = unsafe.Sizeof(ByteAtomicInt64{})
	AlByteAtomic  = unsafe.Alignof(ByteAtomicInt64{})
	OffByteAtomic = unsafe.Offsetof(ByteAtomicInt64{}.A)

	SzTrailAlign64  = unsafe.Sizeof(TrailAlign64{})
	AlTrailAlign64  = unsafe.Alignof(TrailAlign64{})
	SzByteFakeAtom  = unsafe.Sizeof(ByteFakeAtomic{})
	OffByteFakeAtom = unsafe.Offsetof(ByteFakeAtomic{}.A)
	SzTrailZero     = unsafe.Sizeof(TrailZero{})
)
`

	for _, tc := range cases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s, %s): %v", tc.goos, tc.goarch, err)
			}
			imp := buildStdStubImporter(t, spec)
			pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/layoutcheck", map[string]string{
				"layout.go": src,
			})
			if err != nil {
				t.Fatalf("Check failed: %v (diags: %v)", err, pkg.Diagnostics())
			}

			gcSizes := gotypes.SizesFor("gc", tc.gcArch)

			// 1. Ordinary Go func = 1-word *funcval, slices=3w, strings=2w, ifaces=2w, map/chan=1w.
			if got := constInt64(t, pkg, "SzFunc"); got != tc.wantWord {
				t.Fatalf("unsafe.Sizeof(func()) = %d, want %d", got, tc.wantWord)
			}
			if got := constInt64(t, pkg, "AlFunc"); got != tc.wantWord {
				t.Fatalf("unsafe.Alignof(func()) = %d, want %d", got, tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzSlice"); got != 3*tc.wantWord {
				t.Fatalf("unsafe.Sizeof([]int) = %d, want %d", got, 3*tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzString"); got != 2*tc.wantWord {
				t.Fatalf("unsafe.Sizeof(string) = %d, want %d", got, 2*tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzIface"); got != 2*tc.wantWord {
				t.Fatalf("unsafe.Sizeof(any) = %d, want %d", got, 2*tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzMap"); got != tc.wantWord {
				t.Fatalf("unsafe.Sizeof(map) = %d, want %d", got, tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzChan"); got != tc.wantWord {
				t.Fatalf("unsafe.Sizeof(chan) = %d, want %d", got, tc.wantWord)
			}

			// 2. Native cdecl function pointer = 1 physical pointer word (4 on wasm32 vs 8 for Go func!).
			if got := constInt64(t, pkg, "SzCFunc"); got != tc.wantPtr {
				t.Fatalf("unsafe.Sizeof(CFunc) = %d, want %d", got, tc.wantPtr)
			}
			if got := constInt64(t, pkg, "AlCFunc"); got != tc.wantPtr {
				t.Fatalf("unsafe.Alignof(CFunc) = %d, want %d", got, tc.wantPtr)
			}
			if got := constInt64(t, pkg, "SzCFuncAlias"); got != tc.wantPtr {
				t.Fatalf("unsafe.Sizeof(CFuncAlias) = %d, want %d", got, tc.wantPtr)
			}
			cfuncObj := pkg.Lookup("CFunc")
			if cfuncObj == nil || cfuncObj.Type().CallConv() != directive.CallConvCdecl || !cfuncObj.Type().IsNativeFunc() {
				t.Fatalf("CFunc handle mismatch: %+v", cfuncObj.Type())
			}
			if cfuncObj.Type().Size() != tc.wantPtr || cfuncObj.Type().Align() != tc.wantPtr {
				t.Fatalf("CFunc Layout = (%d, %d), want (%d, %d)", cfuncObj.Type().Size(), cfuncObj.Type().Align(), tc.wantPtr, tc.wantPtr)
			}
			cfuncAliasObj := pkg.Lookup("CFuncAlias")
			if cfuncAliasObj.Type().CallConv() != directive.CallConvCdecl || cfuncAliasObj.Type().Size() != tc.wantPtr {
				t.Fatalf("CFuncAlias handle mismatch: cc=%v size=%d", cfuncAliasObj.Type().CallConv(), cfuncAliasObj.Type().Size())
			}

			// 3. struct { F func(); B byte } vs struct { F CFunc; B byte }
			if got, want := constInt64(t, pkg, "SzFnByte"), 2*tc.wantWord; got != want {
				t.Fatalf("Sizeof(FnByte) = %d, want %d", got, want)
			}
			if got, want := constInt64(t, pkg, "OffFnB"), tc.wantWord; got != want {
				t.Fatalf("Offsetof(FnByte.B) = %d, want %d", got, want)
			}
			fnByteT := pkg.Lookup("FnByte").Type()
			if fnByteT.Size() != 2*tc.wantWord || fnByteT.Align() != tc.wantWord {
				t.Fatalf("FnByte.Layout() = %+v", fnByteT.Layout())
			}
			if off, ok := fnByteT.FieldOffset(1); !ok || off != tc.wantWord {
				t.Fatalf("FnByte.FieldOffset(1) = (%d, %v), want (%d, true)", off, ok, tc.wantWord)
			}
			if got, want := constInt64(t, pkg, "SzCFnByte"), 2*tc.wantPtr; got != want {
				t.Fatalf("Sizeof(CFnByte) = %d, want %d", got, want)
			}
			if got, want := constInt64(t, pkg, "OffCFnB"), tc.wantPtr; got != want {
				t.Fatalf("Offsetof(CFnByte.B) = %d, want %d", got, want)
			}

			// 4. structs.HostLayout recognition & C-ABI vs Go-ABI alignment.
			wantGoByteI64Off := tc.wantI64Align
			wantGoByteI64Sz := wantGoByteI64Off + 8
			if got := constInt64(t, pkg, "SzByteI64"); got != wantGoByteI64Sz {
				t.Fatalf("Sizeof(ByteI64) = %d, want %d", got, wantGoByteI64Sz)
			}
			if got := constInt64(t, pkg, "OffByteI64V"); got != wantGoByteI64Off {
				t.Fatalf("Offsetof(ByteI64.V) = %d, want %d", got, wantGoByteI64Off)
			}

			wantHostOff := tc.wantHostI64Algn
			wantHostSz := wantHostOff + 8
			if got := constInt64(t, pkg, "SzHostByteI64"); got != wantHostSz {
				t.Fatalf("Sizeof(HostByteI64) = %d, want %d", got, wantHostSz)
			}
			if got := constInt64(t, pkg, "AlHostByteI64"); got != tc.wantHostI64Algn {
				t.Fatalf("Alignof(HostByteI64) = %d, want %d", got, tc.wantHostI64Algn)
			}
			if got := constInt64(t, pkg, "OffHostV"); got != wantHostOff {
				t.Fatalf("Offsetof(HostByteI64.V) = %d, want %d", got, wantHostOff)
			}

			for _, name := range []string{"HostByteI64", "HostViaAlias", "HostViaDef", "HostViaMarker", "HostEmbedded"} {
				th := pkg.Lookup(name).Type()
				if !th.HasHostLayout() || !th.Layout().HostLayout {
					t.Errorf("%s.HasHostLayout() = false, want true", name)
				}
			}
			genInstT := pkg.Lookup("GenericInst").Type()
			if !genInstT.HasHostLayout() || genInstT.Size() != wantHostSz || genInstT.Align() != tc.wantHostI64Algn {
				t.Errorf("GenericInst HostGeneric[int64] = %+v, want hostLayout=true size=%d align=%d",
					genInstT.Layout(), wantHostSz, tc.wantHostI64Algn)
			}
			for _, name := range []string{"ByteI64", "NonHostContainingHost", "FakeHost"} {
				th := pkg.Lookup(name).Type()
				if th.HasHostLayout() {
					t.Errorf("%s.HasHostLayout() = true, want false", name)
				}
			}

			// 5. sync/atomic.align64 forces 8-byte alignment even on 386!
			baT := pkg.Lookup("ByteAtomicInt64").Type()
			if got := constInt64(t, pkg, "SzByteAtomic"); got != 16 || baT.Size() != 16 {
				t.Fatalf("ByteAtomicInt64 size: unsafe=%d layout=%d, want 16", got, baT.Size())
			}
			if got := constInt64(t, pkg, "AlByteAtomic"); got != 8 || baT.Align() != 8 {
				t.Fatalf("ByteAtomicInt64 align: unsafe=%d layout=%d, want 8", got, baT.Align())
			}
			if got := constInt64(t, pkg, "OffByteAtomic"); got != 8 {
				t.Fatalf("ByteAtomicInt64.A offset: unsafe=%d, want 8", got)
			}
			if off, ok := baT.FieldOffset(1); !ok || off != 8 {
				t.Fatalf("ByteAtomicInt64.FieldOffset(1) = (%d, %v), want (8, true)", off, ok)
			}

			// Cross-check exact parity with stdlib go/types.SizesFor("gc", arch).
			for _, name := range []string{"FnByte", "ByteI64", "ByteAtomicInt64", "TrailAlign64", "ByteFakeAtomic", "TrailZero"} {
				gt := pkg.Lookup(name).Type().GoType()
				th := pkg.Lookup(name).Type()
				if th.Size() != gcSizes.Sizeof(gt) || th.Align() != gcSizes.Alignof(gt) {
					t.Errorf("%s layout (%d, %d) != gcSizes (%d, %d)",
						name, th.Size(), th.Align(), gcSizes.Sizeof(gt), gcSizes.Alignof(gt))
				}
			}

			// Fake my/pkg.align64 must NOT receive 8-byte alignment on 386.
			if tc.goarch == "386" {
				if got := constInt64(t, pkg, "SzByteFakeAtom"); got != 12 {
					t.Fatalf("386 ByteFakeAtomic size = %d, want 12", got)
				}
				if got := constInt64(t, pkg, "OffByteFakeAtom"); got != 4 {
					t.Fatalf("386 ByteFakeAtomic.A offset = %d, want 4", got)
				}
			}
		})
	}

	// Verify overflow safety on huge arrays via SizesFor.
	spec64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	sz := SizesFor(spec64)
	hugeArr := gotypes.NewArray(gotypes.Typ[gotypes.Int64], math.MaxInt64/4)
	if got := sz.Sizeof(hugeArr); got != -1 {
		t.Fatalf("SizesFor.Sizeof(hugeArray) = %d, want -1", got)
	}
}

func TestDirectivesBindingAndValidation(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	winSpec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("MultiFilePublicDirectivesAndCgoFlags", func(t *testing.T) {
		file1 := `package bindings

/*
#cgo LDFLAGS: -lm
#cgo noescape fastCopy
#cgo nocallback fastCopy
#cgo noescape fast_sqrt
#cgo nocallback fast_sqrt
*/
import "C"

//llgo:link puts C.puts
//llgo:link printf C.printf
//llgo:link fastSqrt C.sqrt
//llgo:link fastCopy C.fast_copy
//llgo:link rawSetjmp C.setjmp
//llgo:link ctlz32 llvm.ctlz.i32
//llgo:link pySin py.math.sin
//llgo:link (*Handle).Close C.handle_close
//llgo:link Handle.Val C.handle_val

//go:linkname extSym C.ext_sym
func extSym(x int32) int32

//go:linkname expSym C.exp_sym
func expSym(x int32) int32 { return x + 1 }

//go:linkname extVar C.errno_var
var extVar int32

//go:linkname inlineAsm llgo.asm
func inlineAsm(code string)

//export exported_add
func ExportedAdd(a, b int32) int32 { return a + b }

//go:wasmimport env host_log
func hostLog(ptr, n uint32)

//go:wasmexport wasm_entry
func wasmEntry() int32 { return 0 }

//llgo:nonblocking
//go:noescape
func fastCopy(dst, src *byte, n uintptr) {}
`
		file2 := `package bindings

type Handle struct{ fd int32 }

func puts(s *byte) int32 { return 0 }
func printf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }
func fastSqrt(x float64) float64 { return x }
func rawSetjmp(env *byte) int32 { return 0 }
func ctlz32(x uint32, isZeroPoison bool) uint32 { return 0 }
func pySin(x float64) float64 { return x }

func (h *Handle) Close() {}
func (h Handle) Val() int32 { return h.fd }
`
		// Also verify caller's original *ast.File with flag-only `import "C"` is not mutated.
		fset := token.NewFileSet()
		af1, err := parser.ParseFile(fset, "a.go", file1, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		af2, err := parser.ParseFile(fset, "b.go", file2, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		origImportsLen := len(af1.Imports)
		d1 := directive.ParseFile(fset, af1, linuxSpec.GOOS, linuxSpec.GOARCH, directive.ScopeUser)
		d2 := directive.ParseFile(fset, af2, linuxSpec.GOOS, linuxSpec.GOARCH, directive.ScopeUser)

		info := &gotypes.Info{
			Defs:  make(map[*ast.Ident]gotypes.Object),
			Types: make(map[ast.Expr]gotypes.TypeAndValue),
		}
		pkg, err := (&Config{Target: linuxSpec, Scope: directive.ScopeUser}).Check(
			fset, "example.com/bindings", []*ast.File{af1, af2}, []*directive.FileDirectives{d1, d2}, info,
		)
		if err != nil {
			t.Fatalf("Check failed: %v (diags: %v)", err, pkg.Diagnostics())
		}
		if len(af1.Imports) != origImportsLen {
			t.Fatalf("Check mutated caller's *ast.File Imports: got %d, want %d", len(af1.Imports), origImportsLen)
		}
		if len(info.Defs) == 0 || len(info.Types) == 0 {
			t.Fatal("expected caller's gotypes.Info maps to be populated")
		}

		// Cross-file //llgo:link C.puts
		putsObj := pkg.Lookup("puts")
		ls, ok := putsObj.LinkSpec()
		if !ok || !ls.IsForeign() || ls.TargetSym != "puts" || !ls.IsPullOnly || ls.IsExport || ls.Variadic {
			t.Fatalf("puts LinkSpec = %+v ok=%v", ls, ok)
		}

		// Variadic __llgo_va_list ...any
		printfLS, ok := pkg.Lookup("printf").LinkSpec()
		if !ok || !printfLS.Variadic || printfLS.TargetSym != "printf" {
			t.Fatalf("printf LinkSpec = %+v ok=%v", printfLS, ok)
		}

		// Allowlisted non-blocking C & NoCFence C
		sqrtLS, _ := pkg.Lookup("fastSqrt").LinkSpec()
		if !sqrtLS.IsAllowlistedNonBlocking() {
			t.Fatalf("expected C.sqrt to be allowlisted non-blocking: %+v", sqrtLS)
		}
		setjmpLS, _ := pkg.Lookup("rawSetjmp").LinkSpec()
		if !setjmpLS.IsNoCFence() {
			t.Fatalf("expected C.setjmp to be NoCFence: %+v", setjmpLS)
		}

		// LLVM intrinsic with ImmArgIdx
		ctlzLS, ok := pkg.Lookup("ctlz32").LinkSpec()
		if !ok || !ctlzLS.IsLLVMIntrinsic() || ctlzLS.LLVMIntrinsic == nil ||
			ctlzLS.LLVMIntrinsic.BaseName != "llvm.ctlz" || !slices.Equal(ctlzLS.LLVMIntrinsic.ImmArgIdx, []int{1}) {
			t.Fatalf("ctlz32 LinkSpec = %+v ok=%v", ctlzLS, ok)
		}

		// Python binding
		pyLS, ok := pkg.Lookup("pySin").LinkSpec()
		if !ok || !pyLS.IsPython() || pyLS.TargetSym != "py.math.sin" {
			t.Fatalf("pySin LinkSpec = %+v ok=%v", pyLS, ok)
		}

		// Public llgo.asm builtin
		asmLS, ok := pkg.Lookup("inlineAsm").LinkSpec()
		if !ok || asmLS.Origin != directive.LinkOriginLLGo || asmLS.Builtin != directive.BuiltinAsm || asmLS.IsInternalOnly() {
			t.Fatalf("inlineAsm LinkSpec = %+v ok=%v", asmLS, ok)
		}

		// //go:linkname prototype vs body (import vs export)
		extLS, ok := pkg.Lookup("extSym").LinkSpec()
		if !ok || extLS.IsPullOnly || extLS.IsExport || extLS.TargetSym != "ext_sym" {
			t.Fatalf("extSym LinkSpec = %+v ok=%v", extLS, ok)
		}
		expLS, ok := pkg.Lookup("expSym").LinkSpec()
		if !ok || expLS.IsPullOnly || !expLS.IsExport || expLS.TargetSym != "exp_sym" {
			t.Fatalf("expSym LinkSpec = %+v ok=%v", expLS, ok)
		}

		// External C var
		varLS, ok := pkg.Lookup("extVar").LinkSpec()
		if !ok || !varLS.IsForeign() || varLS.TargetSym != "errno_var" {
			t.Fatalf("extVar LinkSpec = %+v ok=%v", varLS, ok)
		}

		// //export, //go:wasmimport, //go:wasmexport
		addLS, ok := pkg.Lookup("ExportedAdd").LinkSpec()
		if !ok || !addLS.IsExport || addLS.Origin != directive.LinkOriginC || addLS.TargetSym != "exported_add" {
			t.Fatalf("ExportedAdd LinkSpec = %+v ok=%v", addLS, ok)
		}
		wImpLS, ok := pkg.Lookup("hostLog").LinkSpec()
		if !ok || wImpLS.IsExport || wImpLS.WasmModule != "env" || wImpLS.WasmName != "host_log" {
			t.Fatalf("hostLog LinkSpec = %+v ok=%v", wImpLS, ok)
		}
		wExpLS, ok := pkg.Lookup("wasmEntry").LinkSpec()
		if !ok || !wExpLS.IsExport || wExpLS.WasmName != "wasm_entry" {
			t.Fatalf("wasmEntry LinkSpec = %+v ok=%v", wExpLS, ok)
		}

		// //llgo:nonblocking, //go:noescape, #cgo noescape, #cgo nocallback
		fcObj := pkg.Lookup("fastCopy")
		if !fcObj.IsNonBlocking() || !fcObj.IsNoEscape() || !fcObj.IsNoCallback() {
			t.Fatalf("fastCopy flags: nonBlocking=%v noEscape=%v noCallback=%v",
				fcObj.IsNonBlocking(), fcObj.IsNoEscape(), fcObj.IsNoCallback())
		}

		// Cross-file method //llgo:link on (*Handle).Close and Handle.Val
		handleNamed := pkg.Lookup("Handle").Type().GoType().(*gotypes.Named)
		foundClose, foundVal := false, false
		for i := range handleNamed.NumMethods() {
			m := handleNamed.Method(i)
			mh := pkg.Object(m)
			mls, mok := mh.LinkSpec()
			if m.Name() == "Close" {
				foundClose = true
				if !mok || mls.TargetSym != "handle_close" || !mls.IsPullOnly {
					t.Fatalf("(*Handle).Close LinkSpec = %+v ok=%v", mls, mok)
				}
			}
			if m.Name() == "Val" {
				foundVal = true
				if !mok || mls.TargetSym != "handle_val" || !mls.IsPullOnly {
					t.Fatalf("Handle.Val LinkSpec = %+v ok=%v", mls, mok)
				}
			}
		}
		if !foundClose || !foundVal {
			t.Fatalf("missing Handle methods: close=%v val=%v", foundClose, foundVal)
		}
	})

	t.Run("LLGoInternalScopeEnforcement", func(t *testing.T) {
		src := `package rt

//llgointernal:tls
var curM uintptr

//llgointernal:gls
var curG uintptr

//go:linkname funcAddr llgointernal.funcAddr
func funcAddr(fn any) uintptr

//go:linkname funcPC llgointernal.funcPCABI0
func funcPC(fn any) uintptr
`
		// Allowed in ScopeRuntime and ScopeStdPatch.
		for _, sc := range []directive.PackageScope{directive.ScopeRuntime, directive.ScopeStdPatch} {
			pkg, _, err := checkFilesForTest(t, linuxSpec, sc, nil, "runtime", map[string]string{"rt.go": src})
			if err != nil {
				t.Fatalf("scope %v unexpectedly failed: %v (diags: %v)", sc, err, pkg.Diagnostics())
			}
			if !pkg.Lookup("curM").IsTLS() || pkg.Lookup("curM").StorageClass() != StorageTLS {
				t.Fatalf("curM storage = %v, want TLS", pkg.Lookup("curM").StorageClass())
			}
			if !pkg.Lookup("curG").IsGLS() || pkg.Lookup("curG").StorageClass() != StorageGLS {
				t.Fatalf("curG storage = %v, want GLS", pkg.Lookup("curG").StorageClass())
			}
			faLS, ok := pkg.Lookup("funcAddr").LinkSpec()
			if !ok || !faLS.IsInternalOnly() || faLS.Builtin != directive.BuiltinFuncAddr {
				t.Fatalf("funcAddr LinkSpec = %+v ok=%v", faLS, ok)
			}
			pcLS, ok := pkg.Lookup("funcPC").LinkSpec()
			if !ok || !pcLS.IsInternalOnly() || pcLS.Builtin != directive.BuiltinFuncPCABI0 {
				t.Fatalf("funcPC LinkSpec = %+v ok=%v", pcLS, ok)
			}
		}

		// Rejected in ScopeUser.
		pkg, _, err := checkFilesForTest(t, linuxSpec, directive.ScopeUser, nil, "user/pkg", map[string]string{"rt.go": src})
		if err == nil {
			t.Fatal("expected ScopeUser to reject //llgointernal:* directives")
		}
		if !hasDiagCode(pkg.Diagnostics(), "LLGO0103") {
			t.Fatalf("expected LLGO0103 scope diagnostic, got: %v", pkg.Diagnostics())
		}

		// Even if caller passes FileDirectives parsed under ScopeRuntime into a ScopeUser Config.Check,
		// types.Check must still enforce ScopeUser and reject with LLGO0203!
		fset := token.NewFileSet()
		af, perr := parser.ParseFile(fset, "rt.go", src, parser.ParseComments)
		if perr != nil {
			t.Fatal(perr)
		}
		rtDirs := directive.ParseFile(fset, af, linuxSpec.GOOS, linuxSpec.GOARCH, directive.ScopeRuntime)
		pkgBypass, berr := (&Config{Target: linuxSpec, Scope: directive.ScopeUser}).Check(
			fset, "user/bypass", []*ast.File{af}, []*directive.FileDirectives{rtDirs}, nil,
		)
		if berr == nil || !hasDiagCode(pkgBypass.Diagnostics(), "LLGO0203") {
			t.Fatalf("expected ScopeUser Check to emit LLGO0203 against mismatched FileDirectives, got err=%v diags=%v",
				berr, pkgBypass.Diagnostics())
		}
	})

	t.Run("StdcallAndNegativeDirectiveChecks", func(t *testing.T) {
		// stdcall allowed on windows/386.
		winSrc := `package winapi

//llgo:stdcall
type WndProc func(uintptr, uint32) uintptr

//go:linkname getTickCount stdcall.GetTickCount
func getTickCount() uint32
`
		pkg, _, err := checkFilesForTest(t, winSpec, directive.ScopeUser, nil, "example.com/winapi", map[string]string{"win.go": winSrc})
		if err != nil {
			t.Fatalf("windows/386 stdcall failed: %v (diags: %v)", err, pkg.Diagnostics())
		}
		if cc := pkg.Lookup("WndProc").Type().CallConv(); cc != directive.CallConvStdcall {
			t.Fatalf("WndProc CallConv = %v, want stdcall", cc)
		}
		ls, ok := pkg.Lookup("getTickCount").LinkSpec()
		if !ok || ls.Origin != directive.LinkOriginStdcall || ls.TargetSym != "GetTickCount" {
			t.Fatalf("getTickCount LinkSpec = %+v ok=%v", ls, ok)
		}

		// stdcall rejected on linux/amd64.
		pkgLinux, _, err := checkFilesForTest(t, linuxSpec, directive.ScopeUser, nil, "example.com/winapi", map[string]string{"win.go": winSrc})
		if err == nil || !hasDiagCode(pkgLinux.Diagnostics(), "LLGO0201") || !hasDiagCode(pkgLinux.Diagnostics(), "LLGO0205") {
			t.Fatalf("expected non-Windows stdcall to emit LLGO0201 & LLGO0205, got err=%v diags=%v", err, pkgLinux.Diagnostics())
		}

		negCases := []struct {
			name     string
			spec     *target.Spec
			scope    directive.PackageScope
			src      string
			wantCode string
		}{
			{
				name:     "llgo_type_deprecated",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:type C\ntype F func()\n",
				wantCode: "LLGO0105",
			},
			{
				name:     "llgo_link_without_body",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:link puts C.puts\nfunc puts(s *byte) int32\n",
				wantCode: "LLGO0205",
			},
			{
				name:     "llgo_link_undeclared",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:link missing C.missing\nfunc other() {}\n",
				wantCode: "LLGO0205",
			},
			{
				name:     "c_var_with_initializer",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//go:linkname cvar C.cvar\nvar cvar int32 = 42\n",
				wantCode: "LLGO0205",
			},
			{
				name:     "va_list_on_go_func",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\nfunc bad(__llgo_va_list ...any) {}\n",
				wantCode: "LLGO0205",
			},
			{
				name:     "va_list_wrong_type",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:link bad C.bad\nfunc bad(__llgo_va_list ...int32) {}\n",
				wantCode: "LLGO0205",
			},
			{
				name:     "va_list_not_final",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:link bad C.bad\nfunc bad(__llgo_va_list []any, x int32) {}\n",
				wantCode: "LLGO0205",
			},
			{
				name:     "variadic_stdcall_type",
				spec:     winSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:stdcall\ntype Bad func(int32, ...any)\n",
				wantCode: "LLGO0201",
			},
			{
				name:     "cdecl_on_non_func_type",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:cdecl\ntype NotFunc int32\n",
				wantCode: "LLGO0201",
			},
			{
				name:     "cdecl_on_alias",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:cdecl\ntype Alias = func(int32)\n",
				wantCode: "LLGO0201",
			},
			{
				name:     "export_without_body",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//export foo\nfunc foo()\n",
				wantCode: "LLGO0206",
			},
			{
				name:     "wasmimport_with_body",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//go:wasmimport env f\nfunc f() {}\n",
				wantCode: "LLGO0206",
			},
			{
				name:     "wasmexport_without_body",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//go:wasmexport f\nfunc f()\n",
				wantCode: "LLGO0206",
			},
			{
				name:     "conflicting_tls_gls",
				spec:     linuxSpec,
				scope:    directive.ScopeRuntime,
				src:      "package rt\n//llgointernal:tls\n//llgointernal:gls\nvar slot uintptr\n",
				wantCode: "LLGO0204",
			},
		}

		for _, tc := range negCases {
			t.Run(tc.name, func(t *testing.T) {
				p, _, err := checkFilesForTest(t, tc.spec, tc.scope, nil, "example.com/"+tc.name, map[string]string{"neg.go": tc.src})
				if err == nil {
					t.Fatalf("expected error %s, got nil", tc.wantCode)
				}
				if !hasDiagCode(p.Diagnostics(), tc.wantCode) {
					t.Fatalf("expected diag code %s, got: %v", tc.wantCode, p.Diagnostics())
				}
			})
		}
	})
}

func TestCallingConventionValidation(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	winSpec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatal(err)
	}

	validSrc := `package ccvalid

//llgo:cdecl
type CB func(int32) int32

//llgo:cdecl
type CB2 func(int32) int32

var globalBias int32 = 7

func topFn(x int32) int32 { return x + globalBias }

func takeCB(cb CB) CB { return cb }

func okUses() CB {
	var a CB = nil
	var b CB = topFn
	var c CB = func(x int32) int32 { return x + globalBias }
	var d CB2 = CB2(b)
	_ = a
	_ = c
	_ = takeCB(CB(d))
	return b
}
`
	if pkg, _, err := checkFilesForTest(t, linuxSpec, directive.ScopeUser, nil, "example.com/ccvalid", map[string]string{"ok.go": validSrc}); err != nil {
		t.Fatalf("valid cdecl usage failed: %v (diags: %v)", err, pkg.Diagnostics())
	}

	badCases := []struct {
		name string
		spec *target.Spec
		src  string
	}{
		{
			name: "capturing_closure",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad() CB {
	bias := int32(1)
	return func(x int32) int32 { return x + bias }
}
`,
		},
		{
			name: "bound_method_value",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
type S struct{ v int32 }
func (s *S) M(x int32) int32 { return s.v + x }
func bad(s *S) CB { return s.M }
`,
		},
		{
			name: "go_func_var_to_cdecl_assign",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(f func(int32) int32) {
	var cb CB
	cb = f
	_ = cb
}
`,
		},
		{
			name: "go_func_var_to_cdecl_conversion",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(f func(int32) int32) CB {
	return CB(f)
}
`,
		},
		{
			name: "cdecl_to_go_func_assign",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(cb CB) func(int32) int32 {
	return cb
}
`,
		},
		{
			name: "cdecl_to_go_func_param",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func takeGo(f func(int32) int32) {}
func bad(cb CB) { takeGo(cb) }
`,
		},
		{
			name: "go_func_in_struct_literal",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
type Holder struct{ F CB }
func bad(f func(int32) int32) Holder { return Holder{F: f} }
`,
		},
		{
			name: "cdecl_to_stdcall_mismatch",
			spec: winSpec,
			src: `package p
//llgo:cdecl
type CDeclFn func(int32) int32
//llgo:stdcall
type StdFn func(int32) int32
func bad(c CDeclFn) StdFn { return StdFn(c) }
`,
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _, err := checkFilesForTest(t, tc.spec, directive.ScopeUser, nil, "example.com/"+tc.name, map[string]string{"bad.go": tc.src})
			if err == nil {
				t.Fatalf("expected LLGO0202 error for %s, got nil", tc.name)
			}
			if !hasDiagCode(pkg.Diagnostics(), "LLGO0202") {
				t.Fatalf("expected LLGO0202 for %s, got diags: %v", tc.name, pkg.Diagnostics())
			}
		})
	}
}

func TestExportDataDeterminismAndHashStability(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linux386Spec, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}

	makeSrc := func(exportedBody, privHelper, sigParam, fieldDecl, linkSym, extraAttr string) string {
		return `package demo

import "structs"

const (
	Flag  = true
	Neg   = -42
	Big   = 1 << 80
	Ratio = 1.0 / 3.0
	Imag  = 1 + 2i
	Label = "hello\x00llgo"
)

//llgo:cdecl
type Callback func(int32) int32

type Packet struct {
	_ structs.HostLayout
	Kind byte
	` + fieldDecl + `
}

type Node struct {
	Val  int32
	Next *Node
}

func (n *Node) Self() *Node { return n }

type Box[T any] struct {
	_ structs.HostLayout
	V T
}

func NewIntBox() Box[int64] { return Box[int64]{V: 9} }

//llgo:link puts ` + linkSym + `
func puts(s *byte) int32 { return 0 }

//llgo:link ctlz32 llvm.ctlz.i32
func ctlz32(x uint32, z bool) uint32 { return 0 }

` + extraAttr + `
func Compute(` + sigParam + `) int32 {
	` + exportedBody + `
}

` + privHelper + `
`
	}

	check := func(spec *target.Spec, src string) *Package {
		imp := buildStdStubImporter(t, spec)
		pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/demo", map[string]string{"demo.go": src})
		if err != nil {
			t.Fatalf("Check failed: %v (diags: %v)", err, pkg.Diagnostics())
		}
		return pkg
	}

	baseSrc := makeSrc(
		"return a + helper(1)",
		"func helper(x int32) int32 { return x * 2 }",
		"a int32",
		"Payload int64",
		"C.puts",
		"//llgo:nonblocking",
	)
	pkgBase := check(linuxSpec, baseSrc)
	baseHash := pkgBase.ExportHash()
	baseData := pkgBase.ExportData()
	if len(baseData) == 0 || baseHash == ([32]byte{}) {
		t.Fatal("expected non-empty ExportData and non-zero ExportHash")
	}

	// 1. Editing exported function body (adding lines & shifting positions) MUST preserve ExportData/ExportHash identically.
	editedExportedBody := makeSrc(
		"\n\n\n\tx := a + 10\n\ty := x * 3\n\tfor i := int32(0); i < 5; i++ {\n\t\ty += helper(i)\n\t}\n\treturn y",
		"func helper(x int32) int32 { return x * 2 }",
		"a int32",
		"Payload int64",
		"C.puts",
		"//llgo:nonblocking",
	)
	pkgEditedBody := check(linuxSpec, editedExportedBody)
	if pkgEditedBody.ExportHash() != baseHash || !bytes.Equal(pkgEditedBody.ExportData(), baseData) {
		t.Fatal("editing an exported function body changed ExportData/ExportHash")
	}

	// 2. Editing private helper function body & adding another private helper MUST preserve ExportHash identically.
	editedPriv := makeSrc(
		"return a + helper(1)",
		"func helper(x int32) int32 {\n\treturn extra(x + 99)\n}\nfunc extra(z int32) int32 { return z - 1 }",
		"a int32",
		"Payload int64",
		"C.puts",
		"//llgo:nonblocking",
	)
	pkgEditedPriv := check(linuxSpec, editedPriv)
	if pkgEditedPriv.ExportHash() != baseHash || !bytes.Equal(pkgEditedPriv.ExportData(), baseData) {
		t.Fatal("editing/adding private helper function bodies changed ExportData/ExportHash")
	}

	// 3. Modifying exported signature, struct field, //llgo:link, call flags, or target MUST change ExportHash.
	mutants := []struct {
		name string
		pkg  *Package
	}{
		{"sig_change", check(linuxSpec, makeSrc("return int32(a)", "func helper(x int32) int32 { return x }", "a int64", "Payload int64", "C.puts", "//llgo:nonblocking"))},
		{"field_change", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload uint64", "C.puts", "//llgo:nonblocking"))},
		{"unexported_field_added", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload int64; pad uint32", "C.puts", "//llgo:nonblocking"))},
		{"link_change", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload int64", "C.other_puts", "//llgo:nonblocking"))},
		{"flag_change", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload int64", "C.puts", ""))},
		{"target_386", check(linux386Spec, baseSrc)},
	}
	for _, m := range mutants {
		if m.pkg.ExportHash() == baseHash {
			t.Errorf("mutant %q unexpectedly produced identical ExportHash", m.name)
		}
	}

	// 4. Round-trip DecodeExportData verification.
	summary, err := DecodeExportData(baseData)
	if err != nil {
		t.Fatalf("DecodeExportData failed: %v", err)
	}
	if summary.PkgPath != "example.com/demo" || summary.PkgName != "demo" || summary.Hash != baseHash {
		t.Fatalf("unexpected ExportSummary header: %+v", summary)
	}
	if summary.TargetGOOS != "linux" || summary.TargetGOARCH != "amd64" || summary.PtrSize != 8 || summary.WordSize != 8 {
		t.Fatalf("unexpected target ABI in ExportSummary: %+v", summary)
	}
	if c, ok := summary.LookupConst("Big"); !ok || c.ValueKind != constant.Int {
		t.Fatalf("missing Big const: %+v ok=%v", c, ok)
	}
	if c, ok := summary.LookupConst("Ratio"); !ok || c.ValueKind != constant.Float {
		t.Fatalf("missing Ratio const: %+v ok=%v", c, ok)
	}
	if fn, ok := summary.LookupFunc("Compute"); !ok || !fn.Exported || !fn.NonBlocking {
		t.Fatalf("Compute summary mismatch: %+v ok=%v", fn, ok)
	}
	if fn, ok := summary.LookupFunc("puts"); !ok || fn.Exported || fn.Link == nil || fn.Link.TargetSym != "puts" || !fn.Link.IsPullOnly {
		t.Fatalf("puts summary mismatch: %+v ok=%v", fn, ok)
	}
	if fn, ok := summary.LookupFunc("ctlz32"); !ok || fn.Link == nil || fn.Link.LLVMIntrinsic == nil || !slices.Equal(fn.Link.LLVMIntrinsic.ImmArgIdx, []int{1}) {
		t.Fatalf("ctlz32 summary mismatch: %+v ok=%v", fn, ok)
	}
	if cb, ok := summary.LookupType("Callback"); !ok || cb.CallConv != directive.CallConvCdecl {
		t.Fatalf("Callback summary mismatch: %+v ok=%v", cb, ok)
	}
	if pkt, ok := summary.LookupType("Packet"); !ok || !pkt.HostLayout || pkt.Layout.Size != 16 || !slices.Equal(pkt.Layout.FieldOffsets, []int64{0, 0, 8}) {
		t.Fatalf("Packet summary mismatch: %+v ok=%v", pkt, ok)
	}
	if node, ok := summary.LookupType("Node"); !ok || len(node.Methods) != 1 || node.Methods[0].Name != "Self" {
		t.Fatalf("Node summary mismatch: %+v ok=%v", node, ok)
	}

	// Corrupt / truncated / trailing data must return an error cleanly.
	if _, err := DecodeExportData([]byte("BAD")); err == nil {
		t.Fatal("expected error for invalid magic")
	}
	if _, err := DecodeExportData(baseData[:len(baseData)/2]); err == nil {
		t.Fatal("expected error for truncated export data")
	}
	if _, err := DecodeExportData(append(slices.Clone(baseData), 0xFF)); err == nil {
		t.Fatal("expected error for trailing bytes in export data")
	}
}

func TestCrossPackageExportDataImportAndCallConvPropagation(t *testing.T) {
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	stubImp := buildStdStubImporter(t, wasmSpec)

	upstreamSrc := `package lib

import "structs"

const (
	Ratio = 1.0 / 3.0
	Big   = 1 << 90
)

//llgo:cdecl
type Callback func(int32) int32

type HostPacket struct {
	_ structs.HostLayout
	A byte
	B int64
}

type Node struct {
	Val  int32
	Next *Node
}

type Box[T any] struct {
	_ structs.HostLayout
	V T
}

func (b Box[T]) Get() T  { return b.V }
func (b *Box[T]) Set(v T) { b.V = v }

type Number interface {
	~int | ~int64 | float64
}

func Sum1[T Number](xs []T) T {
	var total T
	for _, x := range xs {
		total += x
	}
	return total
}

func Sum2[T Number](a, b T) T { return a + b }

func NewIntBox() Box[int64] { return Box[int64]{V: 123} }

func Register(cb Callback) {}
`
	libPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, stubImp, "example.com/lib", map[string]string{
		"lib.go": upstreamSrc,
	})
	if err != nil {
		t.Fatalf("check upstream lib failed: %v (diags: %v)", err, libPkg.Diagnostics())
	}

	// Build a mid-tier package example.com/mid that imports example.com/lib via L1 ExportData.
	midImp := ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
	}, stubImp)
	midSrc := `package mid

import "example.com/lib"

func Wrap(h lib.HostPacket, cb lib.Callback) (lib.HostPacket, lib.Callback) {
	return h, cb
}
`
	midPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, midImp, "example.com/mid", map[string]string{
		"mid.go": midSrc,
	})
	if err != nil {
		t.Fatalf("check mid package via ExportData failed: %v (diags: %v)", err, midPkg.Diagnostics())
	}

	// Downstream imports BOTH example.com/lib and example.com/mid strictly via L1 ExportData.
	expImp := ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
		"example.com/mid": midPkg.ExportData(),
	}, stubImp)

	downstreamOK := `package app

import (
	"example.com/lib"
	"example.com/mid"
	"unsafe"
)

const (
	SzImportedCB   = unsafe.Sizeof(lib.Callback(nil))
	SzGoFunc       = unsafe.Sizeof((func(int32) int32)(nil))
	SzImportedHost = unsafe.Sizeof(lib.HostPacket{})
	BigPlusOne     = lib.Big + 1
)

func myHandler(x int32) int32 { return x * 2 }

func Use() (lib.Box[int64], *lib.Node, int64) {
	lib.Register(myHandler)
	lib.Register(func(x int32) int32 { return x + 1 })
	h, cb := mid.Wrap(lib.HostPacket{A: 1, B: 2}, myHandler)
	lib.Register(cb)
	_ = h
	var b lib.Box[int64] = lib.NewIntBox()
	b.Set(lib.Sum2(b.Get(), lib.Sum1([]int64{1, 2, 3})))
	n := &lib.Node{Val: 1}
	n.Next = n
	return b, n, b.Get()
}
`
	appPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, expImp, "example.com/app", map[string]string{
		"app.go": downstreamOK,
	})
	if err != nil {
		t.Fatalf("downstream Check via ExportData failed: %v (diags: %v)", err, appPkg.Diagnostics())
	}
	// On wasip1/wasm: imported //llgo:cdecl Callback = 4 bytes (PtrSize), Go func = 8 bytes (WordSize)!
	if got := constInt64(t, appPkg, "SzImportedCB"); got != 4 {
		t.Fatalf("wasm32 unsafe.Sizeof(lib.Callback(nil)) = %d, want 4", got)
	}
	if got := constInt64(t, appPkg, "SzGoFunc"); got != 8 {
		t.Fatalf("wasm32 unsafe.Sizeof(func(int32) int32) = %d, want 8", got)
	}
	if got := constInt64(t, appPkg, "SzImportedHost"); got != 16 {
		t.Fatalf("wasm32 unsafe.Sizeof(lib.HostPacket{}) = %d, want 16", got)
	}

	// Verify imported HostPacket retains HasHostLayout() == true when queried via appPkg.Type(...).
	useSig := appPkg.Lookup("Use").Type().GoType().(*gotypes.Signature)
	boxRes := appPkg.Type(useSig.Results().At(0).Type())
	if !boxRes.HasHostLayout() {
		t.Fatalf("imported lib.Box[int64] lost HasHostLayout(): %+v", boxRes.Layout())
	}

	// Downstream MUST reject Go func variable / capturing closure passed to imported lib.Callback!
	downstreamBad := `package appbad

import "example.com/lib"

func Bad(g func(int32) int32) {
	lib.Register(g)
	k := int32(5)
	lib.Register(func(x int32) int32 { return x + k })
}
`
	badPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, expImp, "example.com/appbad", map[string]string{
		"bad.go": downstreamBad,
	})
	if err == nil {
		t.Fatal("expected downstream LLGO0202 error for Go func / capturing closure passed to imported cdecl Callback")
	}
	ccErrs := 0
	for _, d := range badPkg.Diagnostics() {
		if d.Code == "LLGO0202" {
			ccErrs++
		}
	}
	if ccErrs != 2 {
		t.Fatalf("expected 2 LLGO0202 diagnostics, got %d: %v", ccErrs, badPkg.Diagnostics())
	}
}

func TestGoTypesErrorsMappedToStructuredDiagnostics(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package broken
func f() int {
	return "not an int"
}
`
	pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/broken", map[string]string{
		"broken.go": src,
	})
	if err == nil {
		t.Fatal("expected type error")
	}
	if pkg == nil || !hasDiagCode(pkg.Diagnostics(), "LLGO0200") {
		t.Fatalf("expected LLGO0200 diagnostic, got: %v", pkg.Diagnostics())
	}
	if len(pkg.ExportData()) != 0 || pkg.ExportHash() != ([32]byte{}) {
		t.Fatal("errored package must not produce L1 ExportData/ExportHash")
	}
	// Verify diagnostic spans carry file and line info.
	d0 := pkg.Diagnostics()[0]
	if !d0.Span.IsValid() || !strings.HasSuffix(d0.Span.File, "broken.go") || d0.Span.Line != 3 {
		t.Fatalf("unexpected diagnostic span: %+v", d0)
	}
}

func TestRecursiveErrorRecoveryNilConfigAndConcurrency(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Broken self-referential struct must not panic or stack overflow during layout computation.
	badRec := `package rec
type Bad struct {
	self Bad
}
`
	pkgRec, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/rec", map[string]string{"rec.go": badRec})
	if err == nil || pkgRec == nil || !hasDiagCode(pkgRec.Diagnostics(), "LLGO0200") {
		t.Fatalf("expected LLGO0200 for invalid recursive struct, got err=%v", err)
	}
	_ = pkgRec.Lookup("Bad").Type().Layout()

	// Nil Config, nil FileSet, empty files must succeed safely.
	var nilCfg *Config
	emptyPkg, err := nilCfg.Check(nil, "example.com/empty", nil, nil, nil)
	if err != nil || emptyPkg == nil || emptyPkg.Path() != "example.com/empty" {
		t.Fatalf("nil Config empty Check failed: pkg=%v err=%v", emptyPkg, err)
	}

	// Concurrent reads on a frozen *Package and concurrent ImporterFromExportData under -race.
	stubImp := buildStdStubImporter(t, spec)
	src := `package conc
import "structs"
//llgo:cdecl
type CB func(int32) int32
type Pkt struct {
	_ structs.HostLayout
	A byte
	B int64
}
//llgo:link puts C.puts
func puts(s *byte) int32 { return 0 }
`
	pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, stubImp, "example.com/conc", map[string]string{"conc.go": src})
	if err != nil {
		t.Fatalf("check conc failed: %v", err)
	}
	sharedImp := ImporterFromExportData(map[string][]byte{
		"example.com/conc": pkg.ExportData(),
	}, stubImp)

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkt := pkg.Lookup("Pkt").Type()
			if !pkt.HasHostLayout() || pkt.Size() != 16 {
				t.Errorf("concurrent Pkt layout mismatch: %+v", pkt.Layout())
			}
			cb := pkg.Lookup("CB").Type()
			if cb.CallConv() != directive.CallConvCdecl {
				t.Errorf("concurrent CB CallConv mismatch: %v", cb.CallConv())
			}
			if _, ok := pkg.Lookup("puts").LinkSpec(); !ok {
				t.Errorf("concurrent puts LinkSpec missing")
			}
			if impPkg, ierr := sharedImp.Import("example.com/conc"); ierr != nil || impPkg.Path() != "example.com/conc" {
				t.Errorf("concurrent Import failed: pkg=%v err=%v", impPkg, ierr)
			}
		}()
	}
	wg.Wait()
}

package types

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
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
#cgo noescape fast_copy
#cgo nocallback fast_copy
#cgo noescape plainGoHelper
#cgo nocallback plainGoHelper
*/
import "C"

//llgo:link puts C.puts
//llgo:link printf C.printf
//llgo:link fastSqrt C.sqrt
//llgo:link fastCopy C.fast_copy
//llgo:link rawSetjmp C.setjmp
//llgo:link ctlz32 llvm.ctlz.i32
//llgo:link (*Handle).Close C.handle_close
//llgo:link Handle.Val C.handle_val

//go:linkname extSym C.ext_sym
func extSym(x int32) int32

//go:linkname expSym C.exp_sym
func expSym(x int32) int32 { return x + 1 }

//go:linkname extVar C.errno_var
var extVar int32

//go:linkname srcFile llgo.file
var srcFile *byte

//go:linkname srcLine llgo.line
var srcLine int32

//export exported_add
func ExportedAdd(a, b int32) int32 { return a + b }

//go:wasmimport env host_log
func hostLog(ptr, n uint32)

//go:wasmexport wasm_entry
func wasmEntry() int32 { return 0 }

//llgo:nonblocking
//go:noescape
func fastCopy(dst, src *byte, n uintptr) {}

// Ordinary Go function sharing a #cgo noescape/nocallback symbol name MUST NOT be flagged.
func plainGoHelper(p *byte) {}

// cmd/cgo wrapper matching #cgo noescape/nocallback fast_copy MUST be flagged.
func _Cfunc_fast_copy(dst, src *byte, n uintptr) {}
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

		// Public llgo.file and llgo.line builtins
		fileLS, ok := pkg.Lookup("srcFile").LinkSpec()
		if !ok || fileLS.Origin != directive.LinkOriginLLGo || fileLS.Builtin != directive.BuiltinFile || fileLS.IsInternalOnly() {
			t.Fatalf("srcFile LinkSpec = %+v ok=%v", fileLS, ok)
		}
		lineLS, ok := pkg.Lookup("srcLine").LinkSpec()
		if !ok || lineLS.Origin != directive.LinkOriginLLGo || lineLS.Builtin != directive.BuiltinLine || lineLS.IsInternalOnly() {
			t.Fatalf("srcLine LinkSpec = %+v ok=%v", lineLS, ok)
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
		cfuncWrap := pkg.Lookup("_Cfunc_fast_copy")
		if !cfuncWrap.IsNoEscape() || !cfuncWrap.IsNoCallback() {
			t.Fatalf("_Cfunc_fast_copy flags: noEscape=%v noCallback=%v, want true/true",
				cfuncWrap.IsNoEscape(), cfuncWrap.IsNoCallback())
		}
		plainGo := pkg.Lookup("plainGoHelper")
		if plainGo.IsNoEscape() || plainGo.IsNoCallback() {
			t.Fatalf("ordinary Go function plainGoHelper must not inherit #cgo noescape/nocallback: noEscape=%v noCallback=%v",
				plainGo.IsNoEscape(), plainGo.IsNoCallback())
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

//llgointernal:weak
var weakSym byte

//llgointernal:weak
func weakFn() {}

//go:linkname rawSys llgointernal.syscall
func rawSys(uintptr) uintptr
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
			if !pkg.Lookup("weakSym").IsWeak() || !pkg.Lookup("weakFn").IsWeak() {
				t.Fatalf("weakSym/weakFn expected IsWeak() == true")
			}
			sysLS, ok := pkg.Lookup("rawSys").LinkSpec()
			if !ok || !sysLS.IsInternalOnly() || sysLS.Builtin != directive.BuiltinSyscall {
				t.Fatalf("rawSys LinkSpec = %+v ok=%v", sysLS, ok)
			}
		}

		// Retired llgointernal.funcAddr / funcPCABI0 must fail with LLGO0106 in runtime/stdpatch.
		deadSrc := `package rt
//go:linkname funcAddr llgointernal.funcAddr
func funcAddr(fn any) uintptr

//go:linkname funcPC llgointernal.funcPCABI0
func funcPC(fn any) uintptr
`
		for _, sc := range []directive.PackageScope{directive.ScopeRuntime, directive.ScopeStdPatch} {
			pkg, _, err := checkFilesForTest(t, linuxSpec, sc, nil, "runtime", map[string]string{"dead.go": deadSrc})
			if err == nil || !hasDiagCode(pkg.Diagnostics(), "LLGO0106") {
				t.Fatalf("scope %v: expected LLGO0106 for removed funcAddr/funcPCABI0, got err=%v diags=%v",
					sc, err, pkg.Diagnostics())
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
				name:     "cdecl_on_struct_type",
				spec:     linuxSpec,
				scope:    directive.ScopeUser,
				src:      "package p\n//llgo:cdecl\ntype LegacyStruct struct{ X int32 }\n",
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

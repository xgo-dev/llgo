package directive

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/diag"
)

func TestFileDirectivesReadOnlyIsolation(t *testing.T) {
	// Nil receiver safety.
	var nilFD *FileDirectives
	if nilFD.All() != nil || nilFD.ForNode(nil) != nil || nilFD.HasCgo() || nilFD.CgoFlags() != nil || nilFD.Diagnostics() != nil {
		t.Fatal("nil FileDirectives must return empty/nil results safely")
	}

	node := &ast.Ident{Name: "F"}
	fd := &FileDirectives{
		all: []Directive{
			{
				Kind:          KindGoLinkname,
				LinkOrigin:    LinkOriginLLVM,
				LLVMIntrinsic: &LLVMIntrinsicSpec{FullName: "llvm.fshl.i32", BaseName: "llvm.fshl", ImmArgIdx: []int{2}},
				Patterns:      []string{"a.txt"},
			},
		},
		byNode: map[ast.Node][]int{node: {0}},
		cgo: &CgoFlags{
			CFLAGS:          []string{"-O2"},
			LLVMConfigCalls: []LLVMConfigReq{{FlagKind: "CFLAGS", Args: []string{"--cflags"}}},
			noEscape:        map[string]bool{"foo": true},
			noCallback:      map[string]bool{"bar": true},
			DarwinFramework: []string{"Security"},
		},
		diags: []diag.Diagnostic{{Code: "LLGO001", Message: "orig"}},
	}

	// Mutating slices/pointers returned by All(), ForNode(), CgoFlags(), and Diagnostics()
	// must never write back into fd.
	all := fd.All()
	all[0].Patterns[0] = "corrupted"
	all[0].LLVMIntrinsic.FullName = "corrupted"
	all[0].LLVMIntrinsic.ImmArgIdx[0] = 99
	all[0].Kind = KindInvalid

	forNode := fd.ForNode(node)
	forNode[0].Patterns[0] = "corrupted2"
	forNode[0].LLVMIntrinsic.ImmArgIdx[0] = 77

	cgo := fd.CgoFlags()
	cgo.CFLAGS[0] = "-O0"
	cgo.LLVMConfigCalls[0].Args[0] = "--evil"
	cgo.DarwinFramework[0] = "Evil"
	cgo.noEscape["foo"] = false

	ds := fd.Diagnostics()
	ds[0].Message = "corrupted"

	checkAll := fd.All()
	if checkAll[0].Kind != KindGoLinkname || checkAll[0].Patterns[0] != "a.txt" ||
		checkAll[0].LLVMIntrinsic.FullName != "llvm.fshl.i32" || checkAll[0].LLVMIntrinsic.ImmArgIdx[0] != 2 {
		t.Fatalf("FileDirectives.All() leaked mutable internal state: %+v", checkAll[0])
	}
	checkCgo := fd.CgoFlags()
	if checkCgo.CFLAGS[0] != "-O2" || checkCgo.LLVMConfigCalls[0].Args[0] != "--cflags" ||
		checkCgo.DarwinFramework[0] != "Security" || !checkCgo.IsNoEscape("foo") || !checkCgo.IsNoCallback("bar") {
		t.Fatalf("FileDirectives.CgoFlags() leaked mutable internal state: %+v", checkCgo)
	}
	if got := fd.Diagnostics()[0].Message; got != "orig" {
		t.Fatalf("FileDirectives.Diagnostics() leaked mutable internal state: %q", got)
	}
}

func parseTestSource(t *testing.T, src, goos, goarch string, scope PackageScope) (*ast.File, *FileDirectives) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "test.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("go/parser.ParseFile failed: %v", err)
	}
	return file, ParseFile(fset, file, goos, goarch, scope)
}

func findDeclNode(t *testing.T, file *ast.File, name string) ast.Node {
	t.Helper()
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name == name {
				return d
			}
			for _, k := range methodDeclKeys(d) {
				if k == name {
					return d
				}
			}
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch s := sp.(type) {
				case *ast.TypeSpec:
					if s.Name.Name == name {
						return s
					}
				case *ast.ValueSpec:
					for _, n := range s.Names {
						if n.Name == name {
							return s
						}
					}
				}
			}
		}
	}
	t.Fatalf("declaration %q not found in test AST", name)
	return nil
}

func TestParsePublicLLGoDirectives(t *testing.T) {
	src := `package p

//llgo:cdecl
type Callback func(int32) int32

//llgo:stdcall
type WinProc func(uintptr) uintptr

type Handle struct{}

//llgo:link PullFunc C.pull_func
//llgo:link (*Handle).Close C.handle_close
//llgo:link Handle.Val C.handle_val

func PullFunc() {}
func (h *Handle) Close() {}
func (h Handle) Val() int32 { return 0 }

//llgo:nonblocking
func FastOp() {}
`
	file, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics: %v", ds)
	}

	cbNode := findDeclNode(t, file, "Callback")
	cbDirs := fd.ForNode(cbNode)
	if len(cbDirs) != 1 || cbDirs[0].Kind != KindLLGoCdecl || cbDirs[0].Prefix() != PrefixLLGo || cbDirs[0].IsInternalOnly() || !cbDirs[0].AllowedIn(ScopeUser) {
		t.Fatalf("Callback directives = %+v", cbDirs)
	}

	wpNode := findDeclNode(t, file, "WinProc")
	wpDirs := fd.ForNode(wpNode)
	if len(wpDirs) != 1 || wpDirs[0].Kind != KindLLGoStdcall {
		t.Fatalf("WinProc directives = %+v", wpDirs)
	}

	pfNode := findDeclNode(t, file, "PullFunc")
	pfDirs := fd.ForNode(pfNode)
	if len(pfDirs) != 1 || pfDirs[0].Kind != KindLLGoLink || !pfDirs[0].IsLink() || pfDirs[0].LinkOrigin != LinkOriginC || pfDirs[0].LinkTarget != "pull_func" {
		t.Fatalf("PullFunc directives = %+v", pfDirs)
	}

	closeNode := findDeclNode(t, file, "(*Handle).Close")
	closeDirs := fd.ForNode(closeNode)
	if len(closeDirs) != 1 || closeDirs[0].Kind != KindLLGoLink || closeDirs[0].LocalName != "(*Handle).Close" || closeDirs[0].LinkTarget != "handle_close" {
		t.Fatalf("(*Handle).Close directives = %+v", closeDirs)
	}

	valNode := findDeclNode(t, file, "Handle.Val")
	valDirs := fd.ForNode(valNode)
	if len(valDirs) != 1 || valDirs[0].Kind != KindLLGoLink || valDirs[0].LinkTarget != "handle_val" {
		t.Fatalf("Handle.Val directives = %+v", valDirs)
	}

	fastNode := findDeclNode(t, file, "FastOp")
	fastDirs := fd.ForNode(fastNode)
	if len(fastDirs) != 1 || fastDirs[0].Kind != KindLLGoNonBlocking {
		t.Fatalf("FastOp directives = %+v", fastDirs)
	}
}

func TestLLGoInternalScopeAndDisjointNamespace(t *testing.T) {
	src := `package rt

//llgointernal:tls
var curM uintptr

//llgointernal:gls
var curG uintptr

//go:linkname getAddr llgointernal.funcAddr
func getAddr(fn any) uintptr

//go:linkname getPC llgointernal.funcPCABI0
func getPC(fn any) uintptr
`
	for _, scope := range []PackageScope{ScopeRuntime, ScopeStdPatch} {
		file, fd := parseTestSource(t, src, "linux", "amd64", scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("scope %v: unexpected diagnostics: %v", scope, ds)
		}
		tlsDirs := fd.ForNode(findDeclNode(t, file, "curM"))
		if len(tlsDirs) != 1 || tlsDirs[0].Kind != KindLLGoInternalTLS || tlsDirs[0].Prefix() != PrefixLLGoInternal || !tlsDirs[0].IsInternalOnly() || !tlsDirs[0].AllowedIn(scope) || tlsDirs[0].AllowedIn(ScopeUser) {
			t.Fatalf("scope %v: unexpected TLS directive: %+v", scope, tlsDirs)
		}
		glsDirs := fd.ForNode(findDeclNode(t, file, "curG"))
		if len(glsDirs) != 1 || glsDirs[0].Kind != KindLLGoInternalGLS || !glsDirs[0].IsInternalOnly() {
			t.Fatalf("scope %v: unexpected GLS directive: %+v", scope, glsDirs)
		}
		addrDirs := fd.ForNode(findDeclNode(t, file, "getAddr"))
		if len(addrDirs) != 1 || addrDirs[0].LinkOrigin != LinkOriginLLGoInternal || addrDirs[0].Builtin != BuiltinFuncAddr || !addrDirs[0].IsInternalOnly() {
			t.Fatalf("scope %v: unexpected funcAddr directive: %+v", scope, addrDirs)
		}
		pcDirs := fd.ForNode(findDeclNode(t, file, "getPC"))
		if len(pcDirs) != 1 || pcDirs[0].LinkOrigin != LinkOriginLLGoInternal || pcDirs[0].Builtin != BuiltinFuncPCABI0 {
			t.Fatalf("scope %v: unexpected funcPCABI0 directive: %+v", scope, pcDirs)
		}
	}

	// ScopeUser MUST reject all four internal usages with LLGO0103.
	_, userFD := parseTestSource(t, src, "linux", "amd64", ScopeUser)
	userDiags := userFD.Diagnostics()
	if len(userDiags) != 4 {
		t.Fatalf("ScopeUser expected 4 diagnostics, got %d: %v", len(userDiags), userDiags)
	}
	for _, d := range userDiags {
		if d.Code != "LLGO0103" || !d.IsError() {
			t.Errorf("expected LLGO0103 error, got %+v", d)
		}
	}
	for _, d := range userFD.All() {
		if d.AllowedIn(ScopeUser) {
			t.Errorf("internal directive %+v must report AllowedIn(ScopeUser) == false", d)
		}
	}

	// Disjoint namespace violations MUST be rejected even in ScopeRuntime.
	disjointSrc := `package rt

//llgo:tls
var bad1 uintptr

//llgo:gls
var bad2 uintptr

//llgointernal:cdecl
type Bad3 func()

//llgointernal:nonblocking
func bad4() {}

//go:linkname bad5 llgo.funcAddr
func bad5()

//go:linkname bad6 llgointernal.asm
func bad6()

//go:linkname bad7 llgointernal.keepAlive
func bad7()
`
	_, djFD := parseTestSource(t, disjointSrc, "linux", "amd64", ScopeRuntime)
	if len(djFD.Diagnostics()) < 7 {
		t.Fatalf("expected >=7 namespace/unknown errors, got %d: %v", len(djFD.Diagnostics()), djFD.Diagnostics())
	}
}

func TestLinkOriginsAndLLVMIntrinsics(t *testing.T) {
	src := `package p

//go:linkname goSym runtime.nanotime
func goSym() int64

//go:linkname selfPush
func selfPush() {}

//go:linkname cSqrt C.sqrt
func cSqrt(float64) float64

//go:linkname cppMangled C._ZN3Foo3barEi
func cppMangled(int32)

//go:linkname winAlloc stdcall.VirtualAlloc
func winAlloc(uintptr) uintptr

//go:linkname pySin py.math.sin
func pySin(float64) float64

//go:linkname pyJoin py.os.path.join
func pyJoin()

//go:linkname fshl llvm.fshl.i32
func fshl(a, b, c uint32) uint32

//go:linkname ctlz llvm.ctlz.i64
func ctlz(x uint64, zeroPoison bool) uint64

//go:linkname memcpy llvm.memcpy.p0.p0.i64
func memcpy(dst, src uintptr, n uint64, volatile bool)

//go:linkname crc llvm.aarch64.crc32cb
func crc(a, b uint32) uint32

//go:linkname wasmMem llvm.wasm.memory.size.i32
func wasmMem(idx int32) int32

//go:linkname rawAsm llgo.asm
func rawAsm(string)

//go:linkname rawSys llgo.syscall
func rawSys(uintptr) uintptr

//go:linkname inOtherFile C.external_other
`
	file, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics: %v", ds)
	}

	check := func(name string, wantOrigin LinkOrigin, wantTarget string) Directive {
		t.Helper()
		ds := fd.ForNode(findDeclNode(t, file, name))
		if len(ds) != 1 {
			t.Fatalf("%s: got %d directives, want 1", name, len(ds))
		}
		if ds[0].LinkOrigin != wantOrigin || ds[0].LinkTarget != wantTarget {
			t.Fatalf("%s: got (%v, %q), want (%v, %q)", name, ds[0].LinkOrigin, ds[0].LinkTarget, wantOrigin, wantTarget)
		}
		return ds[0]
	}

	check("goSym", LinkOriginGo, "runtime.nanotime")
	check("selfPush", LinkOriginGo, "")
	check("cSqrt", LinkOriginC, "sqrt")
	check("cppMangled", LinkOriginC, "_ZN3Foo3barEi")
	check("winAlloc", LinkOriginStdcall, "VirtualAlloc")
	check("pySin", LinkOriginPy, "py.math.sin")
	check("pyJoin", LinkOriginPy, "py.os.path.join")

	dFshl := check("fshl", LinkOriginLLVM, "llvm.fshl.i32")
	if dFshl.LLVMIntrinsic == nil || dFshl.LLVMIntrinsic.BaseName != "llvm.fshl" {
		t.Fatalf("fshl intrinsic = %+v", dFshl.LLVMIntrinsic)
	}
	dCtlz := check("ctlz", LinkOriginLLVM, "llvm.ctlz.i64")
	if dCtlz.LLVMIntrinsic == nil || dCtlz.LLVMIntrinsic.BaseName != "llvm.ctlz" || !slices.Equal(dCtlz.LLVMIntrinsic.ImmArgIdx, []int{1}) {
		t.Fatalf("ctlz intrinsic = %+v", dCtlz.LLVMIntrinsic)
	}
	dMemcpy := check("memcpy", LinkOriginLLVM, "llvm.memcpy.p0.p0.i64")
	if dMemcpy.LLVMIntrinsic == nil || dMemcpy.LLVMIntrinsic.BaseName != "llvm.memcpy" || !slices.Equal(dMemcpy.LLVMIntrinsic.ImmArgIdx, []int{3}) {
		t.Fatalf("memcpy intrinsic = %+v", dMemcpy.LLVMIntrinsic)
	}
	dCrc := check("crc", LinkOriginLLVM, "llvm.aarch64.crc32cb")
	if dCrc.LLVMIntrinsic == nil || dCrc.LLVMIntrinsic.BaseName != "llvm.aarch64.crc32cb" {
		t.Fatalf("crc intrinsic = %+v", dCrc.LLVMIntrinsic)
	}
	dWasm := check("wasmMem", LinkOriginLLVM, "llvm.wasm.memory.size.i32")
	if dWasm.LLVMIntrinsic == nil || dWasm.LLVMIntrinsic.BaseName != "llvm.wasm.memory.size" {
		t.Fatalf("wasmMem intrinsic = %+v", dWasm.LLVMIntrinsic)
	}

	dAsm := check("rawAsm", LinkOriginLLGo, "llgo.asm")
	if dAsm.Builtin != BuiltinAsm {
		t.Fatalf("rawAsm builtin = %v, want BuiltinAsm", dAsm.Builtin)
	}
	dSys := check("rawSys", LinkOriginLLGo, "llgo.syscall")
	if dSys.Builtin != BuiltinSyscall {
		t.Fatalf("rawSys builtin = %v, want BuiltinSyscall", dSys.Builtin)
	}

	// Cross-file directive has Target == nil but is preserved in All().
	foundOther := false
	for _, d := range fd.All() {
		if d.LocalName == "inOtherFile" && d.Target == nil && d.LinkOrigin == LinkOriginC && d.LinkTarget == "external_other" {
			foundOther = true
		}
	}
	if !foundOther {
		t.Fatal("cross-file //go:linkname directive not preserved in FileDirectives.All()")
	}

	// Malformed targets.
	badSrc := `package p
//go:linkname a C.
//go:linkname b stdcall.
//go:linkname c py.onlymod
//go:linkname d llvm.
//go:linkname e llvm..bad
func a()
func b()
func c()
func d()
func e()
`
	_, badFD := parseTestSource(t, badSrc, "linux", "amd64", ScopeUser)
	if len(badFD.Diagnostics()) != 5 {
		t.Fatalf("expected 5 malformed link target diagnostics, got %d: %v", len(badFD.Diagnostics()), badFD.Diagnostics())
	}
}

func TestStandardGoDirectivesAndDarwinFrameworks(t *testing.T) {
	src := `//go:build darwin

package p

//go:generate echo ok
//export MyExported
//exporting is just prose and must not trigger
func MyExported() {}

//go:wasmexport run_entry
func runEntry() {}

//go:wasmimport wasi_snapshot_preview1 fd_write
func fdWrite()

//go:embed a.txt "hello world.txt" ` + "`raw file.bin`" + `
var assets []byte

//go:noinline
//go:noescape
//go:nosplit
//go:uintptrescapes
//go:nowritebarrierrec
func runtimeHelper(p uintptr) {}
`
	file, fd := parseTestSource(t, src, "darwin", "arm64", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics: %v", ds)
	}

	expDirs := fd.ForNode(findDeclNode(t, file, "MyExported"))
	if len(expDirs) != 1 || expDirs[0].Kind != KindGoExport || !expDirs[0].IsExport() || expDirs[0].LinkTarget != "MyExported" {
		t.Fatalf("MyExported dirs = %+v", expDirs)
	}
	weDirs := fd.ForNode(findDeclNode(t, file, "runEntry"))
	if len(weDirs) != 1 || weDirs[0].Kind != KindGoWasmExport || !weDirs[0].IsExport() || weDirs[0].WasmName != "run_entry" {
		t.Fatalf("runEntry dirs = %+v", weDirs)
	}
	wiDirs := fd.ForNode(findDeclNode(t, file, "fdWrite"))
	if len(wiDirs) != 1 || wiDirs[0].Kind != KindGoWasmImport || wiDirs[0].WasmModule != "wasi_snapshot_preview1" || wiDirs[0].WasmName != "fd_write" {
		t.Fatalf("fdWrite dirs = %+v", wiDirs)
	}
	embDirs := fd.ForNode(findDeclNode(t, file, "assets"))
	if len(embDirs) != 1 || embDirs[0].Kind != KindGoEmbed || !slices.Equal(embDirs[0].Patterns, []string{"a.txt", "hello world.txt", "raw file.bin"}) {
		t.Fatalf("assets dirs = %+v", embDirs)
	}
	rtDirs := fd.ForNode(findDeclNode(t, file, "runtimeHelper"))
	if len(rtDirs) != 4 || rtDirs[0].Kind != KindGoNoInline || rtDirs[1].Kind != KindGoNoEscape || rtDirs[2].Kind != KindGoNoSplit || rtDirs[3].Kind != KindGoUintptrEscapes {
		t.Fatalf("runtimeHelper dirs = %+v", rtDirs)
	}

	// //go:cgo_import_* and //go:cgo_ldflag are accepted in ScopeStdlib (e.g. crypto/x509/internal/macos)
	// and in cmd/cgo-generated files, while rejected in ordinary ScopeUser files.
	cgoSrc := `//go:build darwin

package macos

//go:cgo_import_dynamic x509_CFRelease CFRelease "/System/Library/Frameworks/CoreFoundation.framework/Versions/A/CoreFoundation"
//go:cgo_import_dynamic x509_SecTrust SecTrust "/System/Library/Frameworks/Security.framework/Versions/A/Security"
//go:cgo_import_dynamic x509_CFEqual CFEqual "/System/Library/Frameworks/CoreFoundation.framework/Versions/A/CoreFoundation"
//go:cgo_import_static _cgo_static_sym
//go:cgo_ldflag "-lm"
`
	_, fdStd := parseTestSource(t, cgoSrc, "darwin", "arm64", ScopeStdPatch)
	if ds := fdStd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("ScopeStdPatch unexpected diagnostics: %v", ds)
	}
	cgo := fdStd.CgoFlags()
	if cgo == nil || !cgo.IsFlagOnly() {
		t.Fatalf("Darwin framework-only file must be flag-only CGo: %+v", cgo)
	}
	if !slices.Equal(cgo.DarwinFramework, []string{"CoreFoundation", "Security"}) {
		t.Fatalf("DarwinFramework = %v, want [CoreFoundation Security]", cgo.DarwinFramework)
	}

	// Ordinary ScopeUser must reject //go:cgo_import_dynamic, //go:cgo_import_static, and //go:cgo_ldflag.
	_, fdUserRejected := parseTestSource(t, cgoSrc, "darwin", "arm64", ScopeUser)
	if len(fdUserRejected.Diagnostics()) != 5 {
		t.Fatalf("ScopeUser expected 5 LLGO0103 diagnostics for //go:cgo_*, got %v", fdUserRejected.Diagnostics())
	}
	for _, d := range fdUserRejected.Diagnostics() {
		if d.Code != "LLGO0103" {
			t.Fatalf("expected LLGO0103 for user //go:cgo_*, got %+v", d)
		}
	}

	// ScopeUser with standard cmd/cgo generated header is permitted.
	genSrc := "// Code generated by cmd/cgo; DO NOT EDIT.\n\n" + cgoSrc
	_, fdGen := parseTestSource(t, genSrc, "darwin", "arm64", ScopeUser)
	if ds := fdGen.Diagnostics(); len(ds) != 0 {
		t.Fatalf("cgo-generated ScopeUser unexpected diagnostics: %v", ds)
	}
}

func TestRetiredLegacyDirectives(t *testing.T) {
	src := `package legacy

const LLGoPackage = "link: -lm"
const LLGoFiles = "wrap.c"

//llgo:export foo
func foo() {}

//llgo:skip
func skipped() {}

//llgo:skipall
//llgo:env FOO=1

//llgo:type C
type OldCFunc func()
`
	_, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)

	var depCount int
	for _, d := range fd.All() {
		if d.IsDeprecated() {
			depCount++
		}
	}
	if depCount != 7 {
		t.Fatalf("expected 7 KindDeprecated directives, got %d (%+v)", depCount, fd.All())
	}
	ds := fd.Diagnostics()
	if len(ds) != 7 {
		t.Fatalf("expected 7 deprecation diagnostics, got %d: %v", len(ds), ds)
	}
	for _, d := range ds {
		if d.Code != "LLGO0105" || !d.IsError() || !strings.Contains(d.Message, "#3337") {
			t.Errorf("deprecation diag must be LLGO0105 mentioning #3337: %+v", d)
		}
	}
}

func TestCgoAndCgoLLGoPreamble(t *testing.T) {
	t.Run("FlagOnlyWithConstraintsAndLLVMConfig", func(t *testing.T) {
		src := `package bindings

/*
#cgo CFLAGS: -O2 -I${SRCDIR}/include
#cgo darwin LDFLAGS: -framework CoreFoundation
#cgo linux LDFLAGS: -lrt
#cgo llgo llvm-config: --link-static core analysis
#cgo llgo,darwin llgo,linux CFLAGS: ${llvm-config --cflags} -Wall
#cgo llgo LDFLAGS: -L/opt ${llvm-config --ldflags --libs core} -lz
#cgo llgo CXXFLAGS: ${pkg-config --cflags openssl}
#cgo pkg-config: zlib
#cgo noescape fast_copy
#cgo nocallback fast_copy
// just a C comment, not C code
*/
import "C"

func shadowC() int {
	C := struct{ x int }{42}
	return C.x
}
`
		_, fd := parseTestSource(t, src, "darwin", "arm64", ScopeUser)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("unexpected diagnostics: %v", ds)
		}
		if !fd.HasCgo() {
			t.Fatal("expected HasCgo() == true")
		}
		cgo := fd.CgoFlags()
		if !cgo.IsFlagOnly() {
			t.Fatal("expected IsFlagOnly() == true when preamble has only #cgo/comments and C is shadowed")
		}
		if !slices.Equal(cgo.CFLAGS, []string{"-O2", "-I${SRCDIR}/include", "-Wall"}) {
			t.Fatalf("CFLAGS = %v", cgo.CFLAGS)
		}
		if !slices.Equal(cgo.LDFLAGS, []string{"-framework", "CoreFoundation", "-L/opt", "-lz"}) {
			t.Fatalf("LDFLAGS = %v", cgo.LDFLAGS)
		}
		if !slices.Equal(cgo.CXXFLAGS, []string{"${pkg-config --cflags openssl}"}) {
			t.Fatalf("CXXFLAGS = %v", cgo.CXXFLAGS)
		}
		if !slices.Equal(cgo.PkgConfig, []string{"zlib"}) {
			t.Fatalf("PkgConfig = %v", cgo.PkgConfig)
		}
		if !cgo.IsNoEscape("fast_copy") || !cgo.IsNoCallback("fast_copy") || cgo.IsNoEscape("other") {
			t.Fatalf("unexpected noescape/nocallback flags: %+v", cgo)
		}
		if len(cgo.LLVMConfigCalls) != 3 {
			t.Fatalf("expected 3 LLVMConfigCalls, got %d: %+v", len(cgo.LLVMConfigCalls), cgo.LLVMConfigCalls)
		}
		if cgo.LLVMConfigCalls[0].FlagKind != "llvm-config" || cgo.LLVMConfigCalls[0].LinkMode != "--link-static" || !slices.Equal(cgo.LLVMConfigCalls[0].Args, []string{"core", "analysis"}) {
			t.Fatalf("LLVMConfigCalls[0] = %+v", cgo.LLVMConfigCalls[0])
		}
		if cgo.LLVMConfigCalls[1].FlagKind != "CFLAGS" || !slices.Equal(cgo.LLVMConfigCalls[1].Args, []string{"--cflags"}) {
			t.Fatalf("LLVMConfigCalls[1] = %+v", cgo.LLVMConfigCalls[1])
		}
		if cgo.LLVMConfigCalls[2].FlagKind != "LDFLAGS" || !slices.Equal(cgo.LLVMConfigCalls[2].Args, []string{"--ldflags", "--libs", "core"}) {
			t.Fatalf("LLVMConfigCalls[2] = %+v", cgo.LLVMConfigCalls[2])
		}
	})

	t.Run("RealCCodeDisablesFlagOnly", func(t *testing.T) {
		src := `package ccode

// #include <math.h>
// #cgo LDFLAGS: -lm
import "C"
`
		_, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
		if !fd.HasCgo() || fd.CgoFlags().IsFlagOnly() {
			t.Fatal("preamble with #include must have IsFlagOnly() == false")
		}
	})

	t.Run("RealCReferenceDisablesFlagOnly", func(t *testing.T) {
		src := `package crefs

// #cgo LDFLAGS: -lm
import "C"

func call() float64 { return float64(C.sqrt(4)) }
`
		_, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
		if !fd.HasCgo() || fd.CgoFlags().IsFlagOnly() {
			t.Fatal("AST referencing C.sqrt must have IsFlagOnly() == false")
		}
	})

	t.Run("NegativeCgoValidation", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
		}{
			{"missing_llgo_on_llvm_config", "package p\n// #cgo llvm-config: core\nimport \"C\"\n"},
			{"missing_llgo_on_second_or_clause", "package p\n// #cgo llgo,linux darwin llvm-config: core\nimport \"C\"\n"},
			{"negated_llgo_on_llvm_config", "package p\n// #cgo !llgo llvm-config: core\nimport \"C\"\n"},
			{"missing_llgo_on_expansion", "package p\n// #cgo darwin CFLAGS: ${llvm-config --cflags}\nimport \"C\"\n"},
			{"missing_llgo_on_second_or_expansion", "package p\n// #cgo llgo,darwin linux LDFLAGS: ${pkg-config --libs foo}\nimport \"C\"\n"},
			{"disallowed_shell_command", "package p\n// #cgo llgo CFLAGS: ${sh -c id}\nimport \"C\"\n"},
			{"disallowed_embedded_var", "package p\n// #cgo llgo CFLAGS: -I${HOME}/inc\nimport \"C\"\n"},
			{"unclosed_expansion", "package p\n// #cgo llgo CFLAGS: ${llvm-config --cflags\nimport \"C\"\n"},
			{"conflicting_link_modes", "package p\n// #cgo llgo llvm-config: --link-static --link-shared core\nimport \"C\"\n"},
			{"missing_colon", "package p\n// #cgo LDFLAGS -lm\nimport \"C\"\n"},
			{"unknown_verb", "package p\n// #cgo llgo BOGUS: -x\nimport \"C\"\n"},
			{"outside_import_C_preamble", "package p\n// #cgo llgo llvm-config: core\n\nimport \"C\"\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, fd := parseTestSource(t, tc.src, "darwin", "arm64", ScopeUser)
				if len(fd.Diagnostics()) == 0 {
					t.Fatalf("%s: expected error diagnostic, got none", tc.name)
				}
				if fd.Diagnostics()[0].Code != "LLGO0110" {
					t.Fatalf("%s: expected LLGO0110, got %+v", tc.name, fd.Diagnostics())
				}
			})
		}
	})
}

func TestSafetyAllowlists(t *testing.T) {
	allowPositive := []string{
		"sqrt", "sin", "cos", "abs", "strlen", "memcpy", "memmove",
		"memset", "memcmp", "malloc", "calloc", "realloc", "free",
	}
	for _, sym := range allowPositive {
		if !IsAllowlistedNonBlockingC(sym) {
			t.Errorf("IsAllowlistedNonBlockingC(%q) = false, want true", sym)
		}
		if IsNoCFenceC(sym) {
			t.Errorf("IsNoCFenceC(%q) = true for pure-leaf allowlisted function", sym)
		}
	}

	allowNegative := []string{
		"qsort", "bsearch", "read", "write", "sleep", "printf",
		"pthread_create", "dlopen", "setjmp", "longjmp", "vfork", "custom_user_fn",
	}
	for _, sym := range allowNegative {
		if IsAllowlistedNonBlockingC(sym) {
			t.Errorf("IsAllowlistedNonBlockingC(%q) = true, want false", sym)
		}
	}

	noCFencePositive := []string{
		"setjmp", "_setjmp", "sigsetjmp", "vfork", "getcontext",
		"longjmp", "_longjmp", "siglongjmp", "swapcontext", "llgo_setjmp", "llgo_longjmp",
	}
	for _, sym := range noCFencePositive {
		if !IsNoCFenceC(sym) {
			t.Errorf("IsNoCFenceC(%q) = false, want true", sym)
		}
		if IsAllowlistedNonBlockingC(sym) {
			t.Errorf("IsAllowlistedNonBlockingC(%q) = true for NoCFence function", sym)
		}
	}

	// Verify strict disjointness across the entire catalog.
	for sym := range allowlistedNonBlockingC {
		if IsNoCFenceC(sym) {
			t.Errorf("catalog overlap: %q is in both allowlistedNonBlockingC and noCFenceC", sym)
		}
	}
}

func TestEdgeCasePlacementAndNilInputs(t *testing.T) {
	// Nil file and nil fset must never panic.
	if fd := ParseFile(nil, nil, "linux", "amd64", ScopeUser); fd == nil || len(fd.All()) != 0 || fd.HasCgo() {
		t.Fatalf("ParseFile(nil, nil, ...) unexpected result: %+v", fd)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "edge.go", "package edge\n//llgo:cdecl\ntype F func()\n", parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fd := ParseFile(nil, file, "linux", "amd64", ScopeUser); len(fd.All()) != 1 || len(fd.Diagnostics()) != 0 {
		t.Fatalf("ParseFile with nil fset failed: all=%+v diags=%+v", fd.All(), fd.Diagnostics())
	}

	negCases := []struct {
		name  string
		scope PackageScope
		src   string
	}{
		{"cdecl_detached", ScopeUser, "package p\n//llgo:cdecl\n\ntype F func()\n"},
		{"cdecl_in_group", ScopeUser, "package p\ntype (\n//llgo:cdecl\nF func()\n)\n"},
		{"cdecl_with_arg", ScopeUser, "package p\n//llgo:cdecl extra\ntype F func()\n"},
		{"link_missing_target", ScopeUser, "package p\n//llgo:link foo\nfunc foo() {}\n"},
		{"link_inside_func", ScopeUser, "package p\nfunc f() {\n//llgo:link f C.f\n}\n"},
		{"linkname_inside_func", ScopeUser, "package p\nfunc f() {\n//go:linkname f C.f\n}\n"},
		{"tls_inside_func", ScopeRuntime, "package p\nfunc f() {\n//llgointernal:tls\nvar x int\n_ = x\n}\n"},
		{"tls_multi_var", ScopeRuntime, "package p\n//llgointernal:tls\nvar a, b int\n"},
		{"tls_on_const", ScopeRuntime, "package p\n//llgointernal:tls\nconst x = 1\n"},
		{"export_on_method", ScopeUser, "package p\ntype T struct{}\n//export M\nfunc (T) M() {}\n"},
		{"wasmexport_on_method", ScopeUser, "package p\ntype T struct{}\n//go:wasmexport M\nfunc (T) M() {}\n"},
		{"wasmimport_on_method", ScopeUser, "package p\ntype T struct{}\n//go:wasmimport mod M\nfunc (T) M()\n"},
		{"cgo_import_dyn_bad_lib", ScopeStdPatch, "package p\n//go:cgo_import_dynamic foo foo \"-Wl,--evil\"\n"},
		{"cgo_rename_dot", ScopeUser, "package p\nimport . \"C\"\n"},
		{"cgo_rename_ident", ScopeUser, "package p\nimport C \"C\"\n"},
		{"cgo_rename_blank", ScopeUser, "package p\nimport _ \"C\"\n"},
		{"wasmimport_missing_arg", ScopeUser, "package p\n//go:wasmimport onlymod\nfunc f()\n"},
		{"wasmexport_missing_arg", ScopeUser, "package p\n//go:wasmexport\nfunc f() {}\n"},
		{"embed_empty", ScopeUser, "package p\n//go:embed\nvar s string\n"},
		{"embed_unterminated_quote", ScopeUser, "package p\n//go:embed \"unterminated\nvar s string\n"},
		{"cgo_noescape_bad_args", ScopeUser, "package p\n// #cgo noescape a b\nimport \"C\"\n"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			_, fd := parseTestSource(t, tc.src, "linux", "amd64", tc.scope)
			if len(fd.Diagnostics()) == 0 {
				t.Fatalf("%s: expected error diagnostic, got none", tc.name)
			}
		})
	}

	// Verify #cgo FFLAGS are preserved (not silently discarded), dot-import "C" is
	// never misclassified as flag-only, and go1.x release tags track the toolchain.
	t.Run("cgo_fflags_and_release_tags", func(t *testing.T) {
		src := `package p

// #cgo go1.21 FFLAGS: -O2
// #cgo go1.999 FFLAGS: -DFUTURE
import "C"
`
		_, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("unexpected diagnostics: %v", ds)
		}
		if got := fd.CgoFlags().FFLAGS; !slices.Equal(got, []string{"-O2"}) {
			t.Fatalf("FFLAGS = %v, want [-O2]", got)
		}
	})

	t.Run("dot_import_c_not_flag_only", func(t *testing.T) {
		_, fd := parseTestSource(t, "package p\nimport . \"C\"\n", "linux", "amd64", ScopeUser)
		if fd.CgoFlags().IsFlagOnly() {
			t.Fatal("import . \"C\" must not be misclassified as IsFlagOnly() == true")
		}
	})

	t.Run("goroot_compat_detached_go_pragma_and_trailing_quote", func(t *testing.T) {
		// Detached //go:noinline separated by a blank line is ignored (matching cmd/compile).
		src := `package p

//go:noinline

func detached() {}

//go:cgo_import_dynamic libc_write write "/usr/lib/libSystem.B.dylib""
`
		_, fd := parseTestSource(t, src, "darwin", "arm64", ScopeStdPatch)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("expected zero diagnostics for GOROOT-compatible detached pragma and trailing quote, got %v", ds)
		}
		var foundNoInline, foundDyn int
		for _, d := range fd.All() {
			if d.Kind == KindGoNoInline {
				foundNoInline++
			}
			if d.Kind == KindGoCgoImportDyn {
				foundDyn++
				if d.LocalName != "libc_write" || d.LinkTarget != "write" {
					t.Fatalf("unexpected cgo_import_dynamic directive: %+v", d)
				}
			}
		}
		if foundNoInline != 0 {
			t.Fatalf("expected detached //go:noinline to be ignored, got %d", foundNoInline)
		}
		if foundDyn != 1 {
			t.Fatalf("expected 1 cgo_import_dynamic directive, got %d", foundDyn)
		}

		// Attaching //go:noinline directly to a non-func declaration still emits LLGO0102.
		_, fdErr := parseTestSource(t, "package p\n//go:noinline\nvar x int\n", "darwin", "arm64", ScopeUser)
		if ds := fdErr.Diagnostics(); len(ds) != 1 || ds[0].Code != "LLGO0102" {
			t.Fatalf("expected LLGO0102 for //go:noinline attached to var, got %v", ds)
		}
	})
}

package irgate_test

import (
	"context"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lower"
	llgoparser "github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

func compileMultiPkgInMemoryIR(spec *target.Spec, deps []struct{ path, src string }, mainPath, mainSrc string) (string, error) {
	checkOne := func(pkgPath, src string, imp gotypes.Importer) (*types.Package, *token.FileSet, *ast.File, *directive.FileDirectives, *gotypes.Info, error) {
		fset := token.NewFileSet()
		file, err := goparser.ParseFile(fset, "pkg.go", src, goparser.ParseComments)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
		info := &gotypes.Info{
			Types:      make(map[ast.Expr]gotypes.TypeAndValue),
			Instances:  make(map[*ast.Ident]gotypes.Instance),
			Defs:       make(map[*ast.Ident]gotypes.Object),
			Uses:       make(map[*ast.Ident]gotypes.Object),
			Implicits:  make(map[ast.Node]gotypes.Object),
			Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
			Scopes:     make(map[ast.Node]*gotypes.Scope),
		}
		tpkg, err := (&types.Config{
			Target:    spec,
			GoVersion: "go1.24",
			Scope:     directive.ScopeUser,
			Importer:  imp,
		}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
		return tpkg, fset, file, fd, info, err
	}

	exports := make(map[string][]byte, len(deps))
	for _, dep := range deps {
		imp := types.ImporterFromExportData(exports, nil)
		depTP, _, _, _, _, err := checkOne(dep.path, dep.src, imp)
		if err != nil {
			return "", fmt.Errorf("typecheck %s: %w", dep.path, err)
		}
		exports[dep.path] = depTP.ExportData()
	}
	var imp gotypes.Importer
	if len(exports) > 0 {
		imp = types.ImporterFromExportData(exports, nil)
	}
	mainTP, fset, file, fd, info, err := checkOne(mainPath, mainSrc, imp)
	if err != nil {
		return "", fmt.Errorf("typecheck %s: %w", mainPath, err)
	}
	goirPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, mainTP, fset, []*ast.File{file}, info)
	if err != nil {
		return "", fmt.Errorf("goir %s: %w", mainPath, err)
	}
	goirPkg.Freeze()
	cgu, err := lower.Run(goirPkg, nil, lower.Options{Target: spec})
	if err != nil {
		return "", fmt.Errorf("lower %s: %w", mainPath, err)
	}
	if err := cgu.Verify(); err != nil {
		return "", fmt.Errorf("cgu.Verify %s: %w", mainPath, err)
	}
	return llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
}

func compileTwoPkgInMemoryIR(spec *target.Spec, depPath, depSrc, mainPath, mainSrc string) (string, error) {
	if depPath == "" {
		return compileMultiPkgInMemoryIR(spec, nil, mainPath, mainSrc)
	}
	return compileMultiPkgInMemoryIR(spec, []struct{ path, src string }{{depPath, depSrc}}, mainPath, mainSrc)
}

var cgoCrossTargetGapManifest = []irGapEntry{}

func TestCGoAndCrossTargetIRRatchet(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	clangPath := be.ClangPath()

	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	win32Spec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatal(err)
	}
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}

	// 1. CGo frontend processing (import "C", flags, structs/enums/typedefs, //export, CString/GoString/GoBytes).
	cgoSrc := `package cgomix

/*
#cgo CFLAGS: -std=c11 -DMY_CFLAG=1
#cgo CPPFLAGS: -DMY_CPPFLAG=1
#cgo CXXFLAGS: -std=c++17
#cgo LDFLAGS: -lm
#include <stdlib.h>

enum ItemKind { KIND_A = 1, KIND_B = 2 };
struct Item { int id; enum ItemKind kind; };
typedef struct Item ItemAlias;
extern int c_sum_item(struct Item it);
*/
import "C"
import "unsafe"

//export GoCgoCallback
func GoCgoCallback(x C.int) C.int { return x + 1 }

func UseCGo(s string) int {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	_ = C.GoString(cs)
	_ = C.GoBytes(unsafe.Pointer(cs), 2)
	var a C.ItemAlias
	a.id = 7
	a.kind = C.KIND_B
	return int(C.c_sum_item(a))
}
`
	fset := token.NewFileSet()
	pf, perr := llgoparser.ParseFile(fset, "cgomix.go", []byte(cgoSrc), linSpec.GOOS, linSpec.GOARCH, directive.ScopeUser)
	if perr != nil {
		t.Fatalf("ParseFile: %v", perr)
	}
	cgoRes, cgoErr := cgo.Process(context.Background(), []*llgoparser.ParsedFile{pf}, cgo.Options{
		PkgPath: "example.com/cgomix",
		Target:  linSpec,
		Fset:    fset,
		Sources: map[string][]byte{"cgomix.go": []byte(cgoSrc)},
	})
	var genTypes, rewritten, expHeader string
	var flagsOK bool
	if cgoErr == nil && cgoRes != nil {
		if cgoRes.GeneratedGoFile != nil {
			genTypes = string(cgoRes.GeneratedGoFile.Content)
		}
		if len(cgoRes.RewrittenFiles) > 0 {
			rewritten = string(cgoRes.RewrittenFiles[0].Content)
		}
		if cgoRes.ExportHeader != nil {
			expHeader = string(cgoRes.ExportHeader.Content)
		}
		if cgoRes.Flags != nil {
			flagsOK = slices.Contains(cgoRes.Flags.CFLAGS, "-DMY_CFLAG=1") &&
				slices.Contains(cgoRes.Flags.CPPFLAGS, "-DMY_CPPFLAG=1") &&
				slices.Contains(cgoRes.Flags.CXXFLAGS, "-std=c++17") &&
				slices.Contains(cgoRes.Flags.LDFLAGS, "-lm")
		}
	}
	add("cgo:import_C_string_bytes_helpers",
		cgoErr == nil && strings.Contains(rewritten, "_Cgo_CString(") && strings.Contains(rewritten, "_Cgo_GoString(") && strings.Contains(rewritten, "_Cgo_GoBytes("),
		fmt.Sprintf("%v", cgoErr))
	add("cgo:flags_cflags_cppflags_cxxflags_ldflags", cgoErr == nil && flagsOK, fmt.Sprintf("%v", cgoErr))
	add("cgo:structs_enums_typedefs",
		cgoErr == nil && strings.Contains(genTypes, "type _Ctype_struct_Item struct") && strings.Contains(genTypes, "_Ctype_ItemAlias") && strings.Contains(genTypes, "_Cconst_KIND_B"),
		fmt.Sprintf("err=%v genTypes=%s", cgoErr, genTypes))
	add("cgo:export_header_and_wrapper", cgoErr == nil && strings.Contains(expHeader, "GoCgoCallback"), fmt.Sprintf("%v", cgoErr))

	// 2. Cross-package variadic C call + c.Func raw pointer extraction vs any/$gowrap.
	const cLibSrc = `package c
import "unsafe"
type Pointer = unsafe.Pointer
func Func(fn any) Pointer { return nil }
`
	const depSrc = `package cdep
type Pair struct { A, B int32 }
//go:linkname CrossFixed C.cross_fixed
func CrossFixed(p Pair) int32
//go:linkname CrossVar C.cross_var
func CrossVar(dst *byte, cap uintptr, fmt *byte, __llgo_va_list ...any) int32
`
	const callerSrc = `package caller
import (
	"unsafe"
	"example.com/cdep"
	"github.com/goplus/lib/c"
)
func takeAny(fn any) any { return fn }
func invokePair(fn func(cdep.Pair) int32, p cdep.Pair) int32 { return fn(p) }
func CallCross(buf, fmtPtr *byte, x int32) int32 { return cdep.CrossVar(buf, 64, fmtPtr, x) }
func ExtractRaw() (unsafe.Pointer, unsafe.Pointer) { return c.Func(cdep.CrossFixed), c.Func(cdep.CrossVar) }
func BoxForReflect() any { return takeAny(cdep.CrossFixed) }
func CallIndirect(p cdep.Pair) int32 { return invokePair(cdep.CrossFixed, p) }
`
	xIR, xErr := compileMultiPkgInMemoryIR(linSpec, []struct{ path, src string }{
		{"github.com/goplus/lib/c", cLibSrc},
		{"example.com/cdep", depSrc},
	}, "example.com/caller", callerSrc)
	var xVerErr error
	if xErr == nil {
		xVerErr = verifyLLVMIRModule(clangPath, "cross_c_interop", xIR)
	}
	xMod := parseIRModule(xIR)
	extFn := xMod.funcs["example.com/caller.ExtractRaw"]
	boxFn := xMod.funcs["example.com/caller.BoxForReflect"]
	add("cgo:cross_pkg_variadic_ir", xErr == nil && xVerErr == nil && strings.Contains(xIR, "declare i32 @cross_var(ptr, i64, ptr, ...)"), fmt.Sprintf("err=%v verify=%v", xErr, xVerErr))
	add("cgo:cross_pkg_raw_c_func_ptr", xErr == nil && xVerErr == nil && extFn != nil && strings.Contains(extFn.raw, "@cross_fixed") && !strings.Contains(extFn.raw, "$gowrap"), fmt.Sprintf("err=%v verify=%v", xErr, xVerErr))
	add("cgo:cross_pkg_any_box_uses_gowrap", xErr == nil && xVerErr == nil && boxFn != nil && strings.Contains(boxFn.raw, `"cross_fixed$gowrap$fval"`), fmt.Sprintf("err=%v verify=%v", xErr, xVerErr))
	add("cgo:cross_pkg_gowrap_thunk", xErr == nil && xVerErr == nil && xMod.funcs["cross_fixed$gowrap"] != nil, fmt.Sprintf("err=%v verify=%v", xErr, xVerErr))

	// 3. Cross-target windows/386 //llgo:stdcall and wasip1/wasm //go:wasmimport + //go:wasmexport.
	stdcallSrc := `package wincb
//llgo:stdcall
type WndProc func(int32, int32) int32
//llgo:stdcall
//export MyWndProc
func MyWndProc(a, b int32) int32 { return a + b }
func Call(a, b int32) int32 { cb := WndProc(MyWndProc); return cb(a, b) }
`
	winIR, winErr := compileTwoPkgInMemoryIR(win32Spec, "", "", "example.com/wincb", stdcallSrc)
	var winVerErr error
	if winErr == nil {
		winVerErr = verifyLLVMIRModule(clangPath, "wincb", winIR)
	}
	_, linRejectErr := compileTwoPkgInMemoryIR(linSpec, "", "", "example.com/wincb", stdcallSrc)
	add("target:windows386_stdcall_ir_and_nonwin_diag", winErr == nil && winVerErr == nil && strings.Contains(winIR, "x86_stdcallcc") && linRejectErr != nil, fmt.Sprintf("win=%v ver=%v linRej=%v", winErr, winVerErr, linRejectErr))

	wasmSrc := `package wasmgate
//go:wasmimport env host_add
func hostAdd(a, b int32) int32
//go:wasmexport wasm_add
func wasmAdd(a, b int32) int32 { return hostAdd(a, b) + 1 }
`
	wasmIR, wasmErr := compileTwoPkgInMemoryIR(wasmSpec, "", "", "example.com/wasmgate", wasmSrc)
	var wasmVerErr error
	if wasmErr == nil {
		wasmVerErr = verifyLLVMIRModule(clangPath, "wasmgate", wasmIR)
	}
	add("target:wasip1_wasmimport_wasmexport_ir", wasmErr == nil && wasmVerErr == nil && strings.Contains(wasmIR, "wasm-import-module") && strings.Contains(wasmIR, "wasm-export-name"), fmt.Sprintf("err=%v ver=%v", wasmErr, wasmVerErr))

	// 4. Build modes (c-archive, c-shared, plugin) CRT and PCLN validation.
	dummyTools := &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "/usr/bin/ld"}
	for _, bm := range []struct {
		name string
		bm   build.BuildMode
		lm   linker.BuildMode
	}{
		{"c-archive", build.ModeCArchive, linker.BuildModeCArchive},
		{"c-shared", build.ModeCShared, linker.BuildModeCShared},
		{"plugin", build.ModePlugin, linker.BuildModePlugin},
	} {
		crtMode, crtErr := linker.ResolveCRTMode(linker.Config{Target: linSpec, Tools: dummyTools, BuildMode: bm.lm})
		pclnErr := build.ValidatePCLNConfig(linSpec, bm.bm, build.PCLNEmbedded, build.PCLNLoadLazy, "", false)
		add("buildmode:"+bm.name, crtErr == nil && crtMode == linker.CRTHostOwned && pclnErr == nil, fmt.Sprintf("crt=%v err=%v pcln=%v", crtMode, crtErr, pclnErr))
	}

	enforceIRRatchet(t, "CGo and Cross-Target IR", checks, cgoCrossTargetGapManifest)
}

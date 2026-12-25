package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestGoIR_StdcallExportSectionAlignExternalVarAndCallbacks(t *testing.T) {
	src := `package cabipkg

//llgo:stdcall
type WinCb func(int32) int32

//go:linkname extStd stdcall.WinExternal
func extStd(x int32) int32

//go:linkname extCounter C.ext_counter
var extCounter int32

//llgo:section .custom_data
//llgo:align 64
var customBuf [16]byte

//export WinExported
//llgo:stdcall
//llgo:section .win_text
func WinExported(x int32) int32 {
	return extStd(x) + extCounter + int32(customBuf[0])
}

func helperGo(x int32) int32 { return x + 1 }

func MakeCallbacks() (WinCb, WinCb) {
	cb1 := WinCb(helperGo)
	cb2 := WinCb(func(x int32) int32 { return x * 2 })
	return cb1, cb2
}
`
	spec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatalf("resolve windows/386: %v", err)
	}
	pkg := buildFromSource(t, "example.com/cabipkg", src, spec, directive.ScopeUser, nil, nil)

	if !pkg.Summary().HasCCallback {
		t.Fatal("expected pkg.Summary().HasCCallback == true")
	}

	winExp := pkg.Func("WinExported")
	if !winExp.Valid() || !winExp.IsDefined() || !winExp.IsExported() {
		t.Fatalf("WinExported valid=%v defined=%v exported=%v", winExp.Valid(), winExp.IsDefined(), winExp.IsExported())
	}
	if winExp.Sig().CallConv() != directive.CallConvStdcall {
		t.Fatalf("WinExported CallConv = %v, want stdcall", winExp.Sig().CallConv())
	}
	if winExp.Section() != ".win_text" {
		t.Fatalf("WinExported Section = %q, want .win_text", winExp.Section())
	}

	// Verify OpForeignCall target keeps stdcall. prefix.
	foundStdCall := false
	for bi := range winExp.NumBlocks() {
		b := winExp.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpForeignCall && v.SymName() == "stdcall.WinExternal" {
				foundStdCall = true
			}
		}
	}
	if !foundStdCall {
		t.Fatalf("expected OpForeignCall stdcall.WinExternal in WinExported:\n%s", winExp.String())
	}

	// Verify external C var has External: true and customBuf has Section & Align.
	var gotExt, gotBuf bool
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		switch g.Sym {
		case "ext_counter":
			gotExt = true
			if !g.External {
				t.Fatalf("ext_counter expected External=true, got %+v", g)
			}
		case "example.com/cabipkg.customBuf":
			gotBuf = true
			if g.External || g.Section != ".custom_data" || g.Align != 64 {
				t.Fatalf("customBuf got %+v, want External=false Section=.custom_data Align=64", g)
			}
		}
	}
	if !gotExt || !gotBuf {
		t.Fatalf("missing expected globals: gotExt=%v gotBuf=%v", gotExt, gotBuf)
	}

	// Verify MakeCallbacks emits OpConvert -> native stdcall type for both Go func and FuncLit.
	mk := pkg.Func("example.com/cabipkg.MakeCallbacks")
	if !mk.Valid() {
		t.Fatal("missing MakeCallbacks")
	}
	nativeConverts := 0
	for bi := range mk.NumBlocks() {
		b := mk.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpConvert && v.Type().IsNativeFunc() && v.Type().CallConv() == directive.CallConvStdcall {
				nativeConverts++
			}
		}
	}
	if nativeConverts != 2 {
		t.Fatalf("expected 2 native stdcall OpConvert ops in MakeCallbacks, got %d:\n%s", nativeConverts, mk.String())
	}
}

func TestValidateDirectExportsRejectsInvalidAndGoOnlyTypes(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		src      string
		wantCode string
	}{
		{"method", "package bad\ntype S struct{}\n//export BadM\nfunc (S) BadM() {}\n", "LLGO0102"},
		{"generic", "package bad\n//export BadG\nfunc BadG[T any](x T) T { return x }\n", "LLGO0161"},
		{"c_keyword", "package bad\n//export switch\nfunc GoodName() {}\n", "LLGO0162"},
		{"unexported", "package bad\n//export c_hid\nfunc hidden() {}\n", "LLGO0163"},
		{"duplicate", "package bad\n//export DupSym\nfunc A() {}\n//export DupSym\nfunc B() {}\n", "LLGO0164"},
		{"variadic", "package bad\n//export BadVar\nfunc BadVar(xs ...int32) {}\n", "LLGO0165"},
		{"string_param", "package bad\n//export BadStr\nfunc BadStr(s string) {}\n", "LLGO0165"},
		{"slice_param", "package bad\n//export BadSlice\nfunc BadSlice(xs []int32) {}\n", "LLGO0165"},
		{"map_param", "package bad\n//export BadMap\nfunc BadMap(m map[int32]int32) {}\n", "LLGO0165"},
		{"iface_param", "package bad\n//export BadIface\nfunc BadIface(x any) {}\n", "LLGO0165"},
		{"go_func_param", "package bad\n//export BadFn\nfunc BadFn(f func()) {}\n", "LLGO0165"},
		{"struct_with_string", "package bad\ntype BadS struct { S string }\n//export BadStruct\nfunc BadStruct(v BadS) {}\n", "LLGO0165"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, "bad.go", tc.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeUser)
			info := &gotypes.Info{
				Types: make(map[ast.Expr]gotypes.TypeAndValue),
				Defs:  make(map[*ast.Ident]gotypes.Object),
				Uses:  make(map[*ast.Ident]gotypes.Object),
			}
			tpkg, err := (&types.Config{
				Target:    spec,
				Scope:     directive.ScopeUser,
				GoVersion: "go1.24",
			}).Check(fset, "example.com/bad", []*ast.File{af}, []*directive.FileDirectives{fd}, info)
			if err != nil {
				if strings.Contains(err.Error(), tc.wantCode) {
					return
				}
				t.Fatalf("types.Check: %v", err)
			}
			_, berr := goir.BuildPackage(goir.BuildConfig{
				Dirs:   []*directive.FileDirectives{fd},
				GOOS:   spec.GOOS,
				GOARCH: spec.GOARCH,
				Scope:  directive.ScopeUser,
			}, tpkg, fset, []*ast.File{af}, info)
			if berr == nil || !strings.Contains(berr.Error(), tc.wantCode) {
				t.Fatalf("expected error containing %s, got: %v", tc.wantCode, berr)
			}
		})
	}
}

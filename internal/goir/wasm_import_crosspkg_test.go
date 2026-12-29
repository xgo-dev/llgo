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

// TestCrossPackageWasmImportDeclPreservesModule verifies that referencing an
// exported //go:wasmimport function from another package by direct call,
// function value (OpFuncAddr), or static global initializer registers a
// bodyless Func declaration with exact WasmImportMod/WasmImportName so wasm-ld
// never sees an import module mismatch (e.g. "env" vs "wasi_snapshot_preview1").
func TestCrossPackageWasmImportDeclPreservesModule(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}

	const depSrc = `package wasidep

//go:wasmimport wasi_snapshot_preview1 proc_exit
func ProcExit(code int32)

//go:wasmimport wasi_snapshot_preview1 sched_yield
func SchedYield() int32

//go:wasmimport custom.host.mod host_ping
func HostPing(v int32) int32
`
	const userSrc = `package user

import "example.com/wasidep"

var StaticPing = wasidep.HostPing

func GetProcExit() func(int32) {
	return wasidep.ProcExit
}

func CallYield() int32 {
	return wasidep.SchedYield()
}
`

	fset := token.NewFileSet()
	depFile, err := parser.ParseFile(fset, "dep.go", depSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse dep: %v", err)
	}
	depFD := directive.ParseFile(fset, depFile, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	depInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	depCfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}
	depTPkg, err := depCfg.Check(fset, "example.com/wasidep", []*ast.File{depFile}, []*directive.FileDirectives{depFD}, depInfo)
	if err != nil {
		t.Fatalf("types.Config.Check(dep): %v", err)
	}

	userFile, err := parser.ParseFile(fset, "user.go", userSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse user: %v", err)
	}
	userFD := directive.ParseFile(fset, userFile, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	userInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	userCfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
		Importer: types.ImporterFromExportData(map[string][]byte{
			"example.com/wasidep": depTPkg.ExportData(),
		}, nil),
	}
	userTPkg, err := userCfg.Check(fset, "example.com/user", []*ast.File{userFile}, []*directive.FileDirectives{userFD}, userInfo)
	if err != nil {
		t.Fatalf("types.Config.Check(user): %v", err)
	}

	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{userFD},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, userTPkg, fset, []*ast.File{userFile}, userInfo)
	if err != nil {
		t.Fatalf("BuildPackage(user): %v", err)
	}

	for _, tc := range []struct {
		sym  string
		mod  string
		name string
	}{
		{"wasi_snapshot_preview1.proc_exit", "wasi_snapshot_preview1", "proc_exit"},
		{"wasi_snapshot_preview1.sched_yield", "wasi_snapshot_preview1", "sched_yield"},
		{"custom.host.mod.host_ping", "custom.host.mod", "host_ping"},
	} {
		fn := pkg.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing cross-package wasmimport Func decl %q", tc.sym)
		}
		if !fn.IsDecl() {
			t.Fatalf("%q expected bodyless decl, got defined func", tc.sym)
		}
		if fn.WasmImportMod() != tc.mod || fn.WasmImportName() != tc.name {
			t.Fatalf("%q wasmimport = (%q, %q), want (%q, %q)",
				tc.sym, fn.WasmImportMod(), fn.WasmImportName(), tc.mod, tc.name)
		}
	}
}

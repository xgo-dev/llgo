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

func TestGoIR_LinkMethodExprAndBoundMethodValue(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package main

type Box struct{ A, B int32 }

//llgo:link (*Box).Add C.c_box_add
//llgo:nonblocking
func (b *Box) Add(d int32) int32 { return 0 }

//llgo:link Box.Sum C.c_box_sum
//llgo:nonblocking
func (b Box) Sum() int32 { return 0 }

func CallExpr(b *Box, d int32) int32 {
	return (*Box).Add(b, d) + Box.Sum(*b)
}

func CallBound(b *Box, d int32) int32 {
	addFn := b.Add
	sumFn := (*b).Sum
	mExpr := (*Box).Sum
	return addFn(d) + sumFn() + mExpr(b)
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}).Check(
		fset, "main", []*ast.File{af}, []*directive.FileDirectives{fd}, info,
	)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{af}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify: %v", err)
	}

	hasNonBlockForeignCall := func(fn goir.Func, sym string) bool {
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpForeignCall && v.SymName() == sym && v.HasFlag(goir.FlagNonBlock) {
					return true
				}
			}
		}
		return false
	}

	callExprFn := pkg.Func("main.CallExpr")
	if !hasNonBlockForeignCall(callExprFn, "c_box_add") || !hasNonBlockForeignCall(callExprFn, "c_box_sum") {
		t.Fatalf("CallExpr missing nonblocking ForeignCall for c_box_add/c_box_sum:\n%s", callExprFn.String())
	}

	// Bound method thunks and method-expression thunk must also emit OpForeignCall
	// with FlagNonBlock (never OpCall to Go symbol).
	var boundAdd, boundSum, mExprThunk bool
	for i := range pkg.NumFuncs() {
		fn := pkg.FuncAt(i)
		sym := fn.Sym()
		if strings.Contains(sym, "$mval") && hasNonBlockForeignCall(fn, "c_box_add") {
			boundAdd = true
		}
		if strings.Contains(sym, "$mval") && hasNonBlockForeignCall(fn, "c_box_sum") {
			boundSum = true
		}
		if strings.Contains(sym, "$expr") && hasNonBlockForeignCall(fn, "c_box_sum") {
			mExprThunk = true
		}
	}
	if !boundAdd || !boundSum || !mExprThunk {
		t.Fatalf("expected ForeignCall+FlagNonBlock in thunks (boundAdd=%v boundSum=%v mExprThunk=%v)", boundAdd, boundSum, mExprThunk)
	}
}

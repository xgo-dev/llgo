package prove_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
	gotypes "go/types"
)

func buildGoSourceForProve(t *testing.T, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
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
	tcfg := types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}
	tpkg, err := tcfg.Check(fset, "main", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	bcfg := goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}
	pkg, err := goir.BuildPackage(bcfg, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	return pkg
}

func TestProvePureLoadForwardingNestedStructSliceBCE(t *testing.T) {
	const src = `package main

type Entry interface {
	Key() uint64
}

type entriesWrapper struct {
	entries []Entry
}

type Iterator struct {
	index   int
	entries *entriesWrapper
}

func (iter *Iterator) Value() Entry {
	if iter.index == -2 {
		return nil
	}
	if iter.entries == nil || iter.index < 0 || iter.index >= len(iter.entries.entries) {
		return nil
	}
	return iter.entries.entries[iter.index]
}

//go:noinline
func mutate(iter *Iterator) {
	iter.index = 999
}

func (iter *Iterator) ValueAfterStore() Entry {
	if iter.entries == nil || iter.index < 0 || iter.index >= len(iter.entries.entries) {
		return nil
	}
	iter.index = 100
	return iter.entries.entries[iter.index]
}

func (iter *Iterator) ValueAfterCall() Entry {
	if iter.entries == nil || iter.index < 0 || iter.index >= len(iter.entries.entries) {
		return nil
	}
	mutate(iter)
	return iter.entries.entries[iter.index]
}

// Regression test: short-circuit OR whose true-arm joins back into false-arm
// must preserve valid SSA dominance for memory Phis.
func ShortCircuitDiamondJoin(a, b *int) int {
	if a == nil || *a == 0 {
		*b = 1
	}
	return *b
}

// Regression test: nested short-circuit merge blocks where an inner
// short-circuit inside dom(outer.fBlk) carries outer's collapsed memory Phi
// across its own pBlk -> tBlk edge must preserve valid memory-SSA dominance.
func NestedGroupedShortCircuitMemPhi(a, b *int, s []int, idx int) int {
	out := 0
	if a != nil && *a != 0 {
		if b != nil && *b != 0 {
			out = *a + *b
		}
		if idx >= 0 && idx < len(s) {
			out += s[idx]
		}
	}
	return out
}

//go:noinline
func (iter *Iterator) Next() bool {
	return iter.index >= 0
}

func LoopInlinedValue(iter *Iterator) {
	for iter.Next() {
		if iter.index == -2 {
			continue
		}
		if iter.entries == nil || iter.index < 0 || iter.index >= len(iter.entries.entries) {
			continue
		}
		_ = iter.entries.entries[iter.index]
	}
}
`
	pkg := buildGoSourceForProve(t, src)
	work := pkg.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	valFn := work.Func("(*main.Iterator).Value")
	if got := countOp(valFn, goir.OpBoundsCheck); got != 0 {
		t.Fatalf("(*Iterator).Value: expected 0 OpBoundsCheck, got %d:\n%s", got, valFn)
	}
	storeFn := work.Func("(*main.Iterator).ValueAfterStore")
	if got := countOp(storeFn, goir.OpBoundsCheck); got == 0 {
		t.Fatalf("(*Iterator).ValueAfterStore: must preserve OpBoundsCheck after store:\n%s", storeFn)
	}
	callFn := work.Func("(*main.Iterator).ValueAfterCall")
	if got := countOp(callFn, goir.OpBoundsCheck); got == 0 {
		t.Fatalf("(*Iterator).ValueAfterCall: must preserve OpBoundsCheck after call:\n%s", callFn)
	}
	loopFn := work.Func("main.LoopInlinedValue")
	if got := countOp(loopFn, goir.OpBoundsCheck); got != 0 {
		t.Fatalf("LoopInlinedValue: expected 0 OpBoundsCheck, got %d:\n%s", got, loopFn)
	}
	nestedFn := work.Func("main.NestedGroupedShortCircuitMemPhi")
	if got := countOp(nestedFn, goir.OpBoundsCheck); got != 0 {
		t.Fatalf("NestedGroupedShortCircuitMemPhi: expected 0 OpBoundsCheck, got %d:\n%s", got, nestedFn)
	}
}

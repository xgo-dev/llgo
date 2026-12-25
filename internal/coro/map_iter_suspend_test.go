package coro_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildCoroMapPkg(t *testing.T, pkgPath, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "mapcoro.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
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
	tpkg, err := (&types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}).Check(
		fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info,
	)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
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

func countGoIROp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == op {
				n++
			}
		}
	}
	return n
}

// TestMapRangeAcrossSuspendPromotesIterToHeap verifies that both Stage 4 escape
// (markCrossSuspendAllocs) and standalone Stage 5 coro (findPromotedAllocs)
// promote the explicit maps.Iter OpAlloc to OpHeapAlloc when `for range map`
// crosses a coroutine suspend point, while keeping non-suspending map iteration
// on the native stack.
func TestMapRangeAcrossSuspendPromotesIterToHeap(t *testing.T) {
	src := `package mapiter

func CrossSuspend(m map[int]int, ch <-chan int) int {
	sum := 0
	for k, v := range m {
		sum += k + v + <-ch
	}
	return sum
}

func PreSuspendDone(m map[int]int, ch <-chan int) int {
	sum := 0
	for k, v := range m {
		sum += k + v
	}
	return sum + <-ch
}

func NoSuspend(m map[int]int) int {
	sum := 0
	for k, v := range m {
		sum += k + v
	}
	return sum
}
`
	pkg := buildCoroMapPkg(t, "example.com/mapiter", src)
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/mapiter"})

	// 1. Stage 4 escape + Stage 5 coro pipeline.
	t.Run("EscapeThenCoro", func(t *testing.T) {
		work := pkg.Derive()
		if err := escape.Run(work, facts, escape.Options{}); err != nil {
			t.Fatalf("escape.Run: %v", err)
		}
		// CrossSuspend's maps.Iter OpAlloc must already be promoted to OpHeapAlloc by Stage 4.
		fnCross := work.Func("example.com/mapiter.CrossSuspend")
		if got := countGoIROp(fnCross, goir.OpHeapAlloc); got != 1 {
			t.Fatalf("CrossSuspend after escape expected 1 OpHeapAlloc, got %d:\n%s", got, fnCross.String())
		}
		if got := countGoIROp(fnCross, goir.OpAlloc); got != 0 {
			t.Fatalf("CrossSuspend after escape expected 0 OpAlloc, got %d:\n%s", got, fnCross.String())
		}
		// PreSuspendDone and NoSuspend must keep maps.Iter on stack (0 OpHeapAlloc).
		for _, sym := range []string{"example.com/mapiter.PreSuspendDone", "example.com/mapiter.NoSuspend"} {
			fn := work.Func(sym)
			if got := countGoIROp(fn, goir.OpHeapAlloc); got != 0 {
				t.Fatalf("%s expected 0 OpHeapAlloc, got %d:\n%s", sym, got, fn.String())
			}
			if got := countGoIROp(fn, goir.OpAlloc); got != 1 {
				t.Fatalf("%s expected 1 OpAlloc, got %d:\n%s", sym, got, fn.String())
			}
		}

		layouts := make(map[string]*coro.FrameLayout)
		if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
			t.Fatalf("coro.LowerInto: %v", err)
		}
		if err := work.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		fl := layouts["example.com/mapiter.CrossSuspend"]
		if fl == nil || len(fl.PtrSlots()) == 0 {
			t.Fatalf("CrossSuspend expected heap *mapIterBuf in coroutine PtrSlots: %+v", fl)
		}
	})

	// 2. Standalone Stage 5 coro (without Stage 4 escape) MUST also promote CrossSuspend's OpAlloc.
	t.Run("StandaloneCoroPromote", func(t *testing.T) {
		layouts := make(map[string]*coro.FrameLayout)
		lowered, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		flCross := layouts["example.com/mapiter.CrossSuspend"]
		if flCross == nil || len(flCross.PromotedAllocs()) != 1 {
			t.Fatalf("CrossSuspend standalone coro expected 1 promoted OpAlloc, got %+v", flCross)
		}
		fnCross := lowered.Func("example.com/mapiter.CrossSuspend")
		if got := countGoIROp(fnCross, goir.OpHeapAlloc); got != 1 {
			t.Fatalf("CrossSuspend lowered expected 1 OpHeapAlloc, got %d:\n%s", got, fnCross.String())
		}
		// PreSuspendDone finishes map iteration before `<-ch`, so its OpAlloc stays on stack!
		flPre := layouts["example.com/mapiter.PreSuspendDone"]
		if flPre == nil || len(flPre.PromotedAllocs()) != 0 {
			t.Fatalf("PreSuspendDone should NOT promote post-dead maps.Iter OpAlloc, got %+v", flPre)
		}
	})
}

func findMapMakeFlag(fn goir.Func) (found bool, hasStackMap bool) {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpMapMake {
				return true, v.HasFlag(goir.FlagStackMap)
			}
		}
	}
	return false, false
}

// TestLocalMapCrossSuspendSkipsFlagStackMap verifies that a local small map
// iterated across a coroutine suspend site does NOT receive FlagStackMap, while
// a local small map fully consumed before the suspend site safely keeps FlagStackMap.
func TestLocalMapCrossSuspendSkipsFlagStackMap(t *testing.T) {
	src := `package localmapcoro

func LocalCrossSuspend(ch <-chan int) int {
	m := make(map[int]int, 4)
	m[1] = 10
	m[2] = 20
	sum := 0
	for k, v := range m {
		sum += k + v + <-ch
	}
	return sum
}

func LocalPreSuspend(ch <-chan int) int {
	m := make(map[int]int, 4)
	m[1] = 10
	m[2] = 20
	sum := m[1] + m[2]
	return sum + <-ch
}
`
	pkg := buildCoroMapPkg(t, "example.com/localmapcoro", src)
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/localmapcoro"})

	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if found, has := findMapMakeFlag(work.Func("example.com/localmapcoro.LocalCrossSuspend")); !found || has {
		t.Fatalf("LocalCrossSuspend map must NOT set FlagStackMap (found=%v has=%v)", found, has)
	}
	if found, has := findMapMakeFlag(work.Func("example.com/localmapcoro.LocalPreSuspend")); !found || !has {
		t.Fatalf("LocalPreSuspend map dead before suspend should keep FlagStackMap (found=%v has=%v)", found, has)
	}
	if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
}

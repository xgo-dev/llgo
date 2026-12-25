package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/types"
)

// TestRuntimeStepGResumeZeroHeapAlloc compiles the real pure-Go runtime overlay
// through Stages 1-6 and verifies that runtime.rtStepGResume performs ZERO
// Go-heap allocations (no OpHeapAlloc in GoIR and no gcAlloc*/gcAllocObject/
// rtAllocZeroed calls in lowered LIR).
func TestRuntimeStepGResumeZeroHeapAlloc(t *testing.T) {
	spec := hostTarget()
	ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27, Freestanding: true})
	if err != nil {
		t.Fatalf("overlay.Resolve(runtime): %v", err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, len(ps.Sources))
	dirs := make([]*directive.FileDirectives, len(ps.Sources))
	for i, sf := range ps.Sources {
		af, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		astFiles[i] = af
		dirs[i] = directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
	}).Check(fset, "runtime", astFiles, dirs, info)
	if err != nil {
		t.Fatalf("types.Check(runtime): %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   dirs,
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeRuntime,
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(runtime): %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{
		EntryID:             "runtime",
		PluginHostOpenWorld: true,
	})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(runtime): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower(runtime): %v", err)
	}

	goFn := coroPkg.Func("runtime.rtStepGResume")
	if !goFn.Valid() {
		t.Fatal("missing runtime.rtStepGResume in GoIR")
	}
	for bi := range goFn.NumBlocks() {
		b := goFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := goFn.Value(b.ValueID(vi))
			if v.Op() == goir.OpHeapAlloc {
				t.Fatalf("runtime.rtStepGResume must have 0 GoIR OpHeapAlloc, found %s in b%d:\n%s",
					v, bi, goFn.String())
			}
		}
	}

	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(runtime): %v", err)
	}
	lirFn := cgu.Func("runtime.rtStepGResume")
	if lirFn == nil {
		t.Fatal("missing runtime.rtStepGResume in lowered LIR")
	}
	for bi := range lirFn.NumBlocks() {
		b := lirFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op != lir.OpCall {
				continue
			}
			if strings.HasPrefix(v.AuxSym, "runtime.gcAlloc") || v.AuxSym == "runtime.rtAllocZeroed" {
				t.Fatalf("runtime.rtStepGResume must NOT call %s in LIR (b%d)",
					v.AuxSym, bi)
			}
		}
	}
}

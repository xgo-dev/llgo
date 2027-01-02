package lower_test

import (
	"go/ast"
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
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildTestGoIRPkg(t *testing.T, spec *target.Spec, pkgPath, src string) *goir.Package {
	t.Helper()
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parse %s: %v", pkgPath, err)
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
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.25",
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("typecheck %s: %v", pkgPath, err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage %s: %v", pkgPath, err)
	}
	if err := gpkg.Verify(); err != nil {
		t.Fatalf("gpkg.Verify %s: %v", pkgPath, err)
	}
	return gpkg
}

func runInlineCoroLower(t *testing.T, spec *target.Spec, pkg *goir.Package, facts *ipa.ProgramFacts) *lir.CGU {
	t.Helper()
	work := pkg.Derive()
	if err := inline.Run(work, facts, inline.Options{
		Target:       spec,
		MaxCost:      inline.DefaultMaxCost,
		OptimizeSize: true,
		MinSize:      true,
	}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	work.Freeze()
	coroPkg, err := coro.Lower(work, facts, coro.Options{})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target:              spec,
		GCCaps:              gc.ProfilePrecise.Caps(),
		HideInternalSymbols: true,
		OptimizeSize:        true,
		MinSize:             true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	return cgu
}

func collectDirectCalls(fn *lir.Func) []string {
	var calls []string
	if fn == nil || fn.NumBlocks() == 0 {
		return nil
	}
	// Walk reachable CFG in DFS execution order starting from entry block 0.
	seen := make([]bool, fn.NumBlocks())
	var walk func(bid ssa.BlockID)
	walk = func(bid ssa.BlockID) {
		if int(bid) < 0 || int(bid) >= fn.NumBlocks() || seen[bid] {
			return
		}
		seen[bid] = true
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym != "" {
				calls = append(calls, v.AuxSym)
			}
		}
		// Visit non-trap successors in control-flow order.
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if fn.Block(succ).Kind() == lir.BlockUnreachable {
				continue
			}
			walk(succ)
		}
	}
	walk(0)
	return calls
}

func TestPureVarInitDCEPositiveAndSoundnessControls(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	const depSrc = `package dep

type Symbol struct {
	Name string
	Kind int
}

var sink int

//go:noinline
func recordSideEffect(v int) int {
	sink += v
	return sink
}

// Dead large static-backed map, closure map, and slice (must be 100% pruned).
var DeadSymbols = map[string][]Symbol{
	"a": {{Name: "A", Kind: 1}},
	"b": {{Name: "B", Kind: 2}},
	"c": {{Name: "C", Kind: 3}},
	"d": {{Name: "D", Kind: 4}},
	"e": {{Name: "E", Kind: 5}},
	"f": {{Name: "F", Kind: 6}},
}

var DeadClosures = map[string]func() int{
	"dead": func() int { return recordSideEffect(99) },
}

var DeadSlice = make([]int, 16)

// Global referenced by func init() must stay live.
var InitUsed = map[string]int{
	"k0": 0, "k1": 1, "k2": 2, "k3": 3, "k4": 4, "k5": 5,
}

// Chained pure globals + impure middle step to test exact InitOrder preservation.
var LiveA = []int{10, 20, 30, 40}
var ImpureTrigger = recordSideEffect(1)
var LiveB = len(LiveA) + ImpureTrigger

// Impure potentially-panicking RHS must stay Pure=false and never be pruned.
var baseDiv int
var ImpureDiv = 100 / baseDiv

func init() {
	if InitUsed["k0"] == 0 {
		recordSideEffect(2)
	}
}

func ReadLiveB() int { return LiveB }
func TouchNothing() int { return 42 }
`

	depPkg := buildTestGoIRPkg(t, spec, "example.com/dep", depSrc)
	depSum := depPkg.Summary()

	helperFor := func(varName string) string {
		target := "example.com/dep." + varName
		for _, st := range depSum.Reach.InitStmts {
			for _, d := range st.Defines {
				if d == target {
					return st.InitFuncSym
				}
			}
		}
		return ""
	}
	deadSymHelper := helperFor("DeadSymbols")
	deadCloHelper := helperFor("DeadClosures")
	deadSliceHelper := helperFor("DeadSlice")
	initUsedHelper := helperFor("InitUsed")
	liveBHelper := helperFor("LiveB")
	if deadSymHelper == "" || deadCloHelper == "" || deadSliceHelper == "" || initUsedHelper == "" || liveBHelper == "" {
		t.Fatalf("expected outlined helpers for pure vars, got sym=%q clo=%q slice=%q initUsed=%q liveB=%q",
			deadSymHelper, deadCloHelper, deadSliceHelper, initUsedHelper, liveBHelper)
	}
	if h := helperFor("ImpureDiv"); h != "" {
		t.Fatalf("ImpureDiv must not be outlined, got %q", h)
	}

	// Case 1: main imports dep and calls TouchNothing() -> Dead* and LiveB pruned,
	// while InitUsed (referenced by init#1), ImpureTrigger, ImpureDiv, and init#1 stay live.
	mainNone := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/dep"}},
		Funcs: []goir.FuncSummary{{
			Sym:         "main.main",
			IsRoot:      true,
			DirectCalls: []string{"example.com/dep.TouchNothing"},
		}},
	}
	factsNone := ipa.Analyze([]*goir.RawSummary{mainNone, depSum}, ipa.PlanOptions{EntryID: "main"})
	pfNone, ok := factsNone.PkgFacts("example.com/dep")
	if !ok || !pfNone.ReachableInit {
		t.Fatalf("dep must keep ReachableInit=true due to impure init(), got ok=%v pf=%+v", ok, pfNone)
	}
	for _, deadH := range []string{deadSymHelper, deadCloHelper, deadSliceHelper, liveBHelper} {
		if factsNone.Func(deadH).Reachable() {
			t.Fatalf("expected dead pure helper %s to be unreachable", deadH)
		}
		if !factsNone.IsPrunedInitHelperCall("example.com/dep", deadH) {
			t.Fatalf("expected IsPrunedInitHelperCall(%s) == true", deadH)
		}
	}
	if !factsNone.Func(initUsedHelper).Reachable() {
		t.Fatalf("negative control (a): InitUsed helper %s referenced by func init() must stay live", initUsedHelper)
	}

	cguNone := runInlineCoroLower(t, spec, depPkg, factsNone)
	if cguNone.Func("example.com/dep.init$resume") != nil {
		t.Fatal("dep.init must not be coroutine-split due to elided pure init helper calls")
	}
	initCalls := collectDirectCalls(cguNone.Func("example.com/dep.init"))
	for _, deadH := range []string{deadSymHelper, deadCloHelper, deadSliceHelper, liveBHelper} {
		if cguNone.Func(deadH) != nil {
			t.Fatalf("pruned helper %s must not be lowered", deadH)
		}
		for _, c := range initCalls {
			if c == deadH {
				t.Fatalf("dep.init must elide call to pruned helper %s (calls=%v)", deadH, initCalls)
			}
		}
	}
	foundInitUsedCall, foundUserInitCall := false, false
	for _, c := range initCalls {
		if c == initUsedHelper {
			foundInitUsedCall = true
		}
		if c == "example.com/dep.init#1" {
			foundUserInitCall = true
		}
	}
	if !foundInitUsedCall || !foundUserInitCall {
		t.Fatalf("dep.init missing live calls: initUsed=%v init#1=%v calls=%v", foundInitUsedCall, foundUserInitCall, initCalls)
	}
	// Verify pruned globals and their backing arrays are absent from cguNone.Globals
	// and $gcRoots (InitUsed still keeps its own $mapk/$mapv and 6 const key strings).
	foundInitTask := false
	mapKCount, mapVCount, mutStaticCount, constStaticCount := 0, 0, 0, 0
	for _, g := range cguNone.Globals {
		if g.Sym == "example.com/dep..inittask" {
			foundInitTask = true
			if len(g.Relocs) != 1 || g.Relocs[0].Sym != "example.com/dep.init" {
				t.Fatalf("dep..inittask relocs = %+v, want [example.com/dep.init]", g.Relocs)
			}
		}
		if g.Sym == "example.com/dep.$gcRoots" {
			for _, rel := range g.Relocs {
				for _, bad := range []string{"DeadSymbols", "DeadClosures", "DeadSlice", "LiveA", "LiveB"} {
					if rel.Sym == "example.com/dep."+bad {
						t.Fatalf("pruned global %s leaked into $gcRoots", rel.Sym)
					}
				}
			}
		}
		if strings.Contains(g.Sym, ".$mapk.") {
			mapKCount++
		}
		if strings.Contains(g.Sym, ".$mapv.") {
			mapVCount++
		}
		if strings.Contains(g.Sym, ".$static.") {
			if g.Const {
				constStaticCount++
			} else {
				mutStaticCount++
			}
		}
		for _, bad := range []string{"DeadSymbols", "DeadClosures", "DeadSlice", "LiveA", "LiveB"} {
			if g.Sym == "example.com/dep."+bad {
				t.Fatalf("pruned global %s leaked into CGU", g.Sym)
			}
		}
	}
	if mapKCount != 1 || mapVCount != 1 || mutStaticCount != 0 || constStaticCount != 6 {
		t.Fatalf("expected only InitUsed map tables (mapk=1, mapv=1, mutStatic=0, constStatic=6), got mapk=%d mapv=%d mutStatic=%d constStatic=%d",
			mapKCount, mapVCount, mutStaticCount, constStaticCount)
	}
	if !foundInitTask {
		t.Fatal("missing example.com/dep..inittask even though stmt 0 (DeadSymbols) was pruned")
	}

	// Case 2: Negative control (b): main calls ReadLiveB() -> LiveB AND transitive LiveA stay live
	// in exact InitOrder (ImpureTrigger before LiveB), and tiny live .init$v omits AttrNoInline.
	mainLive := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/dep"}},
		Funcs: []goir.FuncSummary{{
			Sym:         "main.main",
			IsRoot:      true,
			DirectCalls: []string{"example.com/dep.ReadLiveB"},
		}},
	}
	factsLive := ipa.Analyze([]*goir.RawSummary{mainLive, depSum}, ipa.PlanOptions{EntryID: "main"})
	if !factsLive.Func(liveBHelper).Reachable() {
		t.Fatalf("expected LiveB helper %s to be reachable", liveBHelper)
	}
	if factsLive.Func(deadSymHelper).Reachable() {
		t.Fatalf("DeadSymbols helper %s must remain pruned", deadSymHelper)
	}
	cguLive := runInlineCoroLower(t, spec, depPkg, factsLive)
	liveCalls := collectDirectCalls(cguLive.Func("example.com/dep.init"))
	idxTrigger, idxLiveB, idxInit1 := -1, -1, -1
	for i, c := range liveCalls {
		switch c {
		case "example.com/dep.recordSideEffect":
			idxTrigger = i
		case liveBHelper:
			idxLiveB = i
		case "example.com/dep.init#1":
			idxInit1 = i
		}
	}
	if idxTrigger < 0 || idxLiveB <= idxTrigger || idxInit1 <= idxLiveB {
		t.Fatalf("InitOrder violated in dep.init: trigger=%d liveB=%d init#1=%d calls=%v",
			idxTrigger, idxLiveB, idxInit1, liveCalls)
	}
	liveBFn := cguLive.Func(liveBHelper)
	if liveBFn == nil {
		t.Fatalf("expected live helper %s to be lowered", liveBHelper)
	}
	if liveBFn.Spec.Linkage != lir.LinkInternal {
		t.Fatalf("expected live helper %s LinkInternal, got %v", liveBHelper, liveBFn.Spec.Linkage)
	}
	if liveBFn.Spec.OwnerSym != "example.com/dep.init" {
		t.Fatalf("expected live helper %s OwnerSym=example.com/dep.init, got %q", liveBHelper, liveBFn.Spec.OwnerSym)
	}
	if liveBFn.Spec.Attr&lir.AttrNoInline != 0 {
		t.Fatalf("tiny live helper %s must not set AttrNoInline so LLVM can inline it", liveBHelper)
	}
	hasLiveA := false
	for _, g := range cguLive.Globals {
		if g.Sym == "example.com/dep.LiveA" {
			hasLiveA = true
		}
	}
	if !hasLiveA {
		t.Fatal("transitive LiveA global referenced by live LiveB helper must be retained")
	}

	// Case 3: Negative control (d): PluginHostOpenWorld retains ALL pure var init helpers.
	factsOpen := ipa.Analyze([]*goir.RawSummary{mainNone, depSum}, ipa.PlanOptions{
		EntryID:             "main",
		PluginHostOpenWorld: true,
	})
	for _, h := range []string{deadSymHelper, deadCloHelper, deadSliceHelper, initUsedHelper, liveBHelper} {
		if !factsOpen.Func(h).Reachable() || factsOpen.IsPrunedInitHelperCall("example.com/dep", h) {
			t.Fatalf("PluginHostOpenWorld must keep %s live and unpruned", h)
		}
	}

	// Case 4: Shared stdlib package retains ALL pure var init helpers for entry-independent caching.
	factsShared := ipa.Analyze([]*goir.RawSummary{mainNone, depSum}, ipa.PlanOptions{
		EntryID:        "main",
		KeepAllSafeStd: []string{"example.com/dep"},
	})
	for _, h := range []string{deadSymHelper, deadCloHelper, deadSliceHelper} {
		if !factsShared.Func(h).Reachable() || factsShared.IsPrunedInitHelperCall("example.com/dep", h) {
			t.Fatalf("KeepAllSafeStd must keep %s live and unpruned", h)
		}
	}
}

func TestLowerInitTaskSingleCanonicalInitWithPrunedStmtZero(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	const src = `package inittaskbug

var DeadFirst = []int{1, 2, 3, 4}
var Ran bool

func init() { Ran = true }
`
	pkg := buildTestGoIRPkg(t, spec, "example.com/inittaskbug", src)
	cgu := lir.NewCGU("example.com/inittaskbug", 8)
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{
		SkipInit:        false,
		PrunedInitStmts: []uint32{0},
	}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	found := false
	for _, g := range cgu.Globals {
		if g.Sym == "example.com/inittaskbug..inittask" {
			found = true
			if len(g.Relocs) != 1 || g.Relocs[0].Sym != "example.com/inittaskbug.init" {
				t.Fatalf("unexpected ..inittask relocs: %+v", g.Relocs)
			}
		}
	}
	if !found {
		t.Fatal("lowerInitTask dropped canonical pkg.init when PrunedInitStmts contained 0")
	}
}

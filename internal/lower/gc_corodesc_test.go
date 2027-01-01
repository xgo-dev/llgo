package lower_test

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestCoroFrameDescsEmissionAndRegistration(t *testing.T) {
	const src = `package corodesc

type box struct{ v int }

func (b *box) WaitMethod(ch chan *box) *box {
	got := <-ch
	if got != nil {
		return got
	}
	return b
}

func Wait(ch chan *box, b *box, tag uintptr) *box {
	got := <-ch
	if got != nil {
		return got
	}
	if tag == 0 {
		return b
	}
	return b
}

func main() {
	ch := make(chan *box, 1)
	b := &box{v: 7}
	_ = Wait(ch, b, 1)
	_ = b.WaitMethod(ch)
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parse: %v", err)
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
	}).Check(fset, "main", []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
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
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	rawSum := gpkg.Summary()
	facts := ipa.Analyze([]*goir.RawSummary{rawSum}, ipa.PlanOptions{EntryID: "main"})
	work := gpkg.Derive()
	if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if cgu.Func("main.$registerCoroDescs") != nil {
		t.Fatal("unexpected startup main.$registerCoroDescs helper; descriptors must self-register via coroAllocFrameDesc")
	}
	bitmaps := findGlobal(cgu, "main.$gcCoroBitmaps")
	if bitmaps == nil {
		t.Fatal("missing main.$gcCoroBitmaps global")
	}
	var descNodes int
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if !strings.HasSuffix(g.Sym, "$gcCoroNode") {
			continue
		}
		descNodes++
		if !strings.HasPrefix(g.Sym, "main.$") || g.Linkage != lir.LinkPrivate {
			t.Fatalf("%s must be package-qualified LinkPrivate (got linkage=%v)", g.Sym, g.Linkage)
		}
		sawResume, sawBitmap := false, false
		for _, rel := range g.Relocs {
			if strings.HasSuffix(rel.Sym, "$resume") && rel.Kind == lir.RelocAbsFuncPtr {
				sawResume = true
			}
			if rel.Sym == "main.$gcCoroBitmaps" {
				sawBitmap = true
			}
		}
		if !sawResume || !sawBitmap {
			t.Fatalf("%s relocs missing resume/bitmap: %+v", g.Sym, g.Relocs)
		}
	}
	if descNodes < 2 {
		t.Fatalf("expected >= 2 $gcCoroNode descriptors (Wait + WaitMethod), got %d", descNodes)
	}
	var descCalls int
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if strings.HasSuffix(fn.Spec.Sym, "$gcCoroReg") {
			t.Fatalf("unexpected $gcCoroReg startup helper: %s", fn.Spec.Sym)
		}
		descCalls += countCallSym(fn, "runtime.coroAllocFrameDesc")
		descCalls += countCallSym(fn, "__llgo.coro.ensureFrame")
	}
	if descCalls == 0 {
		t.Fatal("expected coroutine allocation calls referencing coroAllocFrameDesc / ensureFrame")
	}
	// Sharding MUST keep every $resume LinkInternal and every $gcCoroNode LinkPrivate (zero cross-shard promotion).
	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{MinFuncsToShard: 1, FixedBuckets: 2, TargetShardWeight: 1})
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	for _, sc := range shards {
		for _, fn := range sc.Funcs {
			if fn != nil && fn.NumBlocks() > 0 && strings.HasSuffix(fn.Spec.Sym, "$resume") && fn.Spec.Linkage != lir.LinkInternal {
				t.Fatalf("sharded %s promoted to %v, want LinkInternal", fn.Spec.Sym, fn.Spec.Linkage)
			}
		}
		for i := range sc.Globals {
			g := &sc.Globals[i]
			if strings.HasSuffix(g.Sym, "$gcCoroNode") && g.Linkage != lir.LinkPrivate {
				t.Fatalf("sharded %s promoted to %v, want LinkPrivate", g.Sym, g.Linkage)
			}
		}
	}
	// Under ProfileNoGC, zero coroutine descriptors are emitted.
	cguNoGC, err := lower.Run(work, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfileNoGC.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(NoGC): %v", err)
	}
	if findGlobal(cguNoGC, "main.$gcCoroBitmaps") != nil {
		t.Fatal("unexpected main.$gcCoroBitmaps under ProfileNoGC")
	}

	// Verify Wasm32 (ws=8, as=4) emits valid LLVM IR with zero duplicate decls.
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	wFset := token.NewFileSet()
	wPF, err := parser.ParseFile(wFset, "p.go", []byte(src), wasmSpec.GOOS, wasmSpec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("wasm parse: %v", err)
	}
	wInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	wTPkg, err := (&types.Config{Target: wasmSpec, GoVersion: "go1.25", Scope: directive.ScopeUser}).Check(wFset, "main", []*ast.File{wPF.AST}, []*directive.FileDirectives{wPF.Directives}, wInfo)
	if err != nil {
		t.Fatalf("wasm typecheck: %v", err)
	}
	wGPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{wPF.Directives},
		GOOS:         wasmSpec.GOOS,
		GOARCH:       wasmSpec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   wasmSpec.WordSize(),
		PhysAddrSize: wasmSpec.PtrSize(),
	}, wTPkg, wFset, []*ast.File{wPF.AST}, wInfo)
	if err != nil {
		t.Fatalf("wasm BuildPackage: %v", err)
	}
	wFacts := ipa.Analyze([]*goir.RawSummary{wGPkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	wWork := wGPkg.Derive()
	if err := coro.LowerInto(wWork, wFacts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("wasm coro.LowerInto: %v", err)
	}
	if err := wWork.VerifyAndFreeze(); err != nil {
		t.Fatalf("wasm VerifyAndFreeze: %v", err)
	}
	wCGU, err := lower.Run(wWork, wFacts, lower.Options{
		Target: wasmSpec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("wasm lower.Run: %v", err)
	}
	wIR, err := llvm.EmitIR(wCGU, backend.Options{Target: wasmSpec})
	if err != nil {
		t.Fatalf("wasm EmitIR: %v", err)
	}
	for _, line := range strings.Split(wIR, "\n") {
		if strings.Contains(line, "$gcCoroNode") {
			t.Logf("WASM IR: %s", line)
		}
		if strings.HasPrefix(line, "declare ") && strings.Contains(line, "$gcCoroNode") {
			t.Fatalf("unexpected function declaration for data global: %s", line)
		}
	}
}

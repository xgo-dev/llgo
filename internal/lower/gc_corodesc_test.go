package lower_test

import (
	"encoding/binary"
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

func lowerCoroTestSrc(t *testing.T, goos, goarch, src string, caps gc.GCModeCaps) (*target.Spec, *goir.Package, *lir.CGU) {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parse(%s/%s): %v", goos, goarch, err)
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
		t.Fatalf("typecheck(%s/%s): %v", goos, goarch, err)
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
		t.Fatalf("BuildPackage(%s/%s): %v", goos, goarch, err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{gpkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	work := gpkg.Derive()
	if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto(%s/%s): %v", goos, goarch, err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(%s/%s): %v", goos, goarch, err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{
		Target: spec,
		GCCaps: caps,
	})
	if err != nil {
		t.Fatalf("lower.Run(%s/%s): %v", goos, goarch, err)
	}
	return spec, work, cgu
}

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

func WaitWide(ch chan *box, makeBox func(int) *box) *box {
	p00, p01, p02, p03 := makeBox(0), makeBox(1), makeBox(2), makeBox(3)
	p04, p05, p06, p07 := makeBox(4), makeBox(5), makeBox(6), makeBox(7)
	p08, p09, p10, p11 := makeBox(8), makeBox(9), makeBox(10), makeBox(11)
	p12, p13, p14, p15 := makeBox(12), makeBox(13), makeBox(14), makeBox(15)
	p16, p17, p18, p19 := makeBox(16), makeBox(17), makeBox(18), makeBox(19)
	p20, p21, p22, p23 := makeBox(20), makeBox(21), makeBox(22), makeBox(23)
	p24, p25, p26, p27 := makeBox(24), makeBox(25), makeBox(26), makeBox(27)
	got := <-ch
	if got != nil {
		return got
	}
	sum := p00.v + p01.v + p02.v + p03.v + p04.v + p05.v + p06.v + p07.v +
		p08.v + p09.v + p10.v + p11.v + p12.v + p13.v + p14.v + p15.v +
		p16.v + p17.v + p18.v + p19.v + p20.v + p21.v + p22.v + p23.v +
		p24.v + p25.v + p26.v + p27.v
	if sum == 0 {
		return p00
	}
	return p27
}

func main() {
	ch := make(chan *box, 1)
	b := &box{v: 7}
	_ = Wait(ch, b, 1)
	_ = b.WaitMethod(ch)
	_ = WaitWide(ch, func(i int) *box { return &box{v: i} })
}
`
	_, work, cgu := lowerCoroTestSrc(t, "linux", "amd64", src, gc.ProfilePrecise.Caps())

	if cgu.Func("main.$registerCoroDescs") != nil {
		t.Fatal("unexpected startup main.$registerCoroDescs helper")
	}
	if findGlobal(cgu, "main.$gcCoroBitmaps") != nil {
		t.Fatal("unexpected legacy main.$gcCoroBitmaps global")
	}

	// Verify ZERO writable $gcCoroNode globals and that WaitWide emits a
	// deduplicated read-only LinkOnceODR rtti.corodesc.* blob with 0 relocs.
	var wideGlobals int
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if strings.HasSuffix(g.Sym, "$gcCoroNode") {
			t.Fatalf("unexpected writable legacy $gcCoroNode global: %s", g.Sym)
		}
		if !strings.HasPrefix(g.Sym, "rtti.corodesc.") {
			continue
		}
		wideGlobals++
		if !g.Const || !g.UnnamedAddr || g.Linkage != lir.LinkOnceODR || g.Vis != lir.VisHidden || g.Align != 4 {
			t.Fatalf("%s bad attributes: const=%v unnamed=%v link=%v vis=%v align=%d",
				g.Sym, g.Const, g.UnnamedAddr, g.Linkage, g.Vis, g.Align)
		}
		if len(g.Relocs) != 0 {
			t.Fatalf("%s must have 0 relocations, got %+v", g.Sym, g.Relocs)
		}
		if len(g.Data) < 8 {
			t.Fatalf("%s too short: %d bytes", g.Sym, len(g.Data))
		}
		nWords := binary.LittleEndian.Uint32(g.Data[:4])
		if nWords <= 29 {
			t.Fatalf("%s nWords=%d, want >29 for wideHolder coroutine", g.Sym, nWords)
		}
		if g.Data[4]&1 == 0 {
			t.Fatalf("%s bitmap missing Child bit 0: %x", g.Sym, g.Data[4:])
		}
	}
	if wideGlobals != 1 {
		t.Fatalf("expected exactly 1 read-only rtti.corodesc.* global for WaitWide (compact Wait/WaitMethod must be 100%% inline), got %d", wideGlobals)
	}

	// Verify Wait and WaitMethod pass an odd inline immediate to coroAllocFrameDesc / ensureFrame.
	var inlineCalls, wideCalls int
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if strings.HasSuffix(fn.Spec.Sym, "$gcCoroReg") {
			t.Fatalf("unexpected $gcCoroReg startup helper: %s", fn.Spec.Sym)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				var descIdx int
				switch v.AuxSym {
				case "runtime.coroAllocFrameDesc", "__llgo.pm.coroAllocFrameDesc":
					descIdx = 1
				case "__llgo.coro.ensureFrame":
					descIdx = 2
				default:
					continue
				}
				if v.NumArgs() <= descIdx {
					continue
				}
				dv := fn.Value(v.Arg(descIdx).ID)
				if dv.Op == lir.OpConstInt && (dv.AuxInt&1) == 1 {
					inlineCalls++
				} else if dv.Op == lir.OpPtrToInt {
					wideCalls++
				}
			}
		}
	}
	if inlineCalls < 2 {
		t.Fatalf("expected >=2 odd inline coro desc calls (Wait + WaitMethod), got %d", inlineCalls)
	}
	if wideCalls < 1 {
		t.Fatalf("expected >=1 wide ptrtoint coro desc call (WaitWide), got %d", wideCalls)
	}

	// Sharding MUST keep every $resume LinkInternal and replicate rtti.corodesc.*
	// cleanly with zero cross-shard promotion.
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
	}

	// Under ProfileNoGC, zero coroutine descriptors are emitted.
	spec64, _ := target.Resolve("linux", "amd64", "")
	cguNoGC, err := lower.Run(work, nil, lower.Options{
		Target: spec64,
		GCCaps: gc.ProfileNoGC.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(NoGC): %v", err)
	}
	for i := range cguNoGC.Globals {
		if strings.HasPrefix(cguNoGC.Globals[i].Sym, "rtti.corodesc.") {
			t.Fatalf("unexpected %s under ProfileNoGC", cguNoGC.Globals[i].Sym)
		}
	}

	// Verify 32-bit (linux/386) and Wasm32 (wasip1/wasm, ws=8 as=4) emit valid
	// LLVM IR with zero duplicate function declarations for wide descriptors.
	for _, tc := range []struct{ goos, goarch string }{
		{"linux", "386"},
		{"wasip1", "wasm"},
	} {
		sp, _, tcCGU := lowerCoroTestSrc(t, tc.goos, tc.goarch, src, gc.ProfilePrecise.Caps())
		ir, err := llvm.EmitIR(tcCGU, backend.Options{Target: sp})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		if !strings.Contains(ir, "rtti.corodesc.") {
			t.Fatalf("%s/%s IR missing rtti.corodesc.* wide descriptor", tc.goos, tc.goarch)
		}
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, "declare ") && strings.Contains(line, "rtti.corodesc.") {
				t.Fatalf("%s/%s unexpected function decl for data global: %s", tc.goos, tc.goarch, line)
			}
		}
	}
}

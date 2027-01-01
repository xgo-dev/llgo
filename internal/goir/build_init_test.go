package goir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
)

func TestBuildPkgInitChunkingAndPruningCompat(t *testing.T) {
	// 1. Small package (<= 64 dynamic var inits and <= 512 values) must NOT emit $p0 chunks.
	smallSrc := `package smallinit

func mk(x int) int { return x + 1 }

var A = mk(1)
var B = mk(2)
var C = mk(3)
`
	smallPkg := buildGoIRPkgFromSrc(t, "example.com/smallinit", smallSrc)
	if smallPkg.Func("example.com/smallinit.init$p0").Valid() {
		t.Fatal("small pkg.init must not emit .init$p0 chunk")
	}
	if smallPkg.NumInitSyms() != 1 || smallPkg.Symbol(smallPkg.InitSym(0)) != "example.com/smallinit.init" {
		t.Fatalf("unexpected InitSyms on small pkg: %d", smallPkg.NumInitSyms())
	}

	// 2. Giant package (> 64 dynamic var inits) must chunk sequentially into .init$p0, .init$p1, ...
	var sb strings.Builder
	sb.WriteString("package biginit\n\n//go:noinline\nfunc mk(x int) int { return x*3 + 1 }\n\n")
	sb.WriteString("var DeadStatic = []int{1, 2, 3, 4}\n")
	const numVars = 140
	for i := range numVars {
		fmt.Fprintf(&sb, "var V%03d = mk(%d)\n", i, i)
	}
	sb.WriteString("var userRan bool\nfunc init() { userRan = true }\n")
	bigPkg := buildGoIRPkgFromSrc(t, "example.com/biginit", sb.String())

	if bigPkg.NumInitSyms() != 1 || bigPkg.Symbol(bigPkg.InitSym(0)) != "example.com/biginit.init" {
		t.Fatalf("chunked pkg.init must retain single InitSym example.com/biginit.init, got %d", bigPkg.NumInitSyms())
	}
	initFn := bigPkg.Func("example.com/biginit.init")
	p0 := bigPkg.Func("example.com/biginit.init$p0")
	p1 := bigPkg.Func("example.com/biginit.init$p1")
	if !initFn.Valid() || !p0.Valid() || !p1.Valid() {
		t.Fatalf("expected .init, .init$p0, and .init$p1; got init=%v p0=%v p1=%v",
			initFn.Valid(), p0.Valid(), p1.Valid())
	}
	if !p0.IsNoInline() || !p1.IsNoInline() {
		t.Fatalf("expected PolicyNoInline on .init$pN chunks, got p0=%v p1=%v", p0.IsNoInline(), p1.IsNoInline())
	}

	// Verify sequential call order in pkg.init: $p0 -> $p1 -> init#1.
	ir := initFn.String()
	iP0 := strings.Index(ir, "[example.com/biginit.init$p0]")
	iP1 := strings.Index(ir, "[example.com/biginit.init$p1]")
	iU := strings.Index(ir, "[example.com/biginit.init#1]")
	if iP0 < 0 || iP1 <= iP0 || iU <= iP1 {
		t.Fatalf("expected sequential calls $p0 -> $p1 -> init#1 in pkg.init, got:\n%s", ir)
	}

	// Verify RawSummary.Reach.InitStmts preserves every top-level init statement + user init,
	// and IPA + staticdata pruning remains 100% intact.
	sum := bigPkg.Summary()
	if sum == nil || sum.Reach == nil {
		t.Fatal("missing RawSummary.Reach")
	}
	// 1 static var (DeadStatic) + numVars dynamic vars + 1 user init()
	wantStmts := 1 + numVars + 1
	if len(sum.Reach.InitStmts) != wantStmts {
		t.Fatalf("InitStmts count = %d, want %d", len(sum.Reach.InitStmts), wantStmts)
	}
	if !sum.Reach.InitStmts[0].Pure || len(sum.Reach.InitStmts[0].Defines) != 1 || sum.Reach.InitStmts[0].Defines[0] != "example.com/biginit.DeadStatic" {
		t.Fatalf("unexpected InitStmts[0] for DeadStatic: %+v", sum.Reach.InitStmts[0])
	}

	// Verify IPA marks .init$p0/.init$p1 live when init is reachable and prunes DeadStatic.
	mainPkg := buildGoIRPkgFromSrc(t, "main", "package main\nfunc main() {}\n")
	mainSum := mainPkg.Summary()
	mainSum.Reach.Imports = append(mainSum.Reach.Imports, "example.com/biginit")
	facts := ipa.Analyze([]*goir.RawSummary{mainSum, sum}, ipa.PlanOptions{EntryID: "main"})
	pf, ok := facts.PkgFacts("example.com/biginit")
	if !ok || !pf.ReachableInit {
		t.Fatalf("expected biginit ReachableInit=true, got ok=%v pf=%+v", ok, pf)
	}
	if !facts.Func("example.com/biginit.init$p0").Reachable() || !facts.Func("example.com/biginit.init$p1").Reachable() {
		t.Fatalf("expected IPA to keep .init$p0 and .init$p1 reachable")
	}
	if len(pf.PrunedInitStmts) == 0 || pf.PrunedInitStmts[0] != 0 {
		t.Fatalf("expected DeadStatic (stmt 0) in PrunedInitStmts, got %v", pf.PrunedInitStmts)
	}
	cgu := lir.NewCGU("example.com/biginit", 8)
	if err := staticdata.Lower(bigPkg, cgu, staticdata.Options{SkipInit: !pf.ReachableInit}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
}

func TestMem2RegPrunesDeadPhiCyclesInNestedLoops(t *testing.T) {
	// Block-local variables defined inside switch arms of an outer loop that
	// also contain inner loops/merges create multi-node Phi-to-Phi cycles under
	// minimal Cytron IDF placement. Live-Phi mark-sweep must prune all of them
	// while keeping genuinely loop-carried Phis (acc, i) intact.
	const src = `package phicycle

//go:noinline
func work(x int) int { return x*3 + 1 }

func LoopSwitch(ops []int) int {
	acc := 0
	for i := 0; i < len(ops); i++ {
		switch ops[i] {
		case 1:
			a := work(i)
			for j := 0; j < 2; j++ {
				acc += a + j
			}
		case 2:
			b := work(i + 1)
			c := work(i + 2)
			if b > c {
				acc += b
			} else {
				acc += c
			}
		case 3:
			d := work(i + 3)
			e := work(i + 4)
			f := work(i + 5)
			for k := 0; k < 2; k++ {
				acc += d + e + f + k
			}
		}
	}
	return acc
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/phicycle", src)
	fn := pkg.Func("example.com/phicycle.LoopSwitch")
	if !fn.Valid() {
		t.Fatal("missing LoopSwitch")
	}
	// Count non-memory OpPhis on the outer loop header (first block with back-edge).
	maxHeaderPhis := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		phis := 0
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			if !v.IsMemory() {
				phis++
			}
		}
		if phis > maxHeaderPhis {
			maxHeaderPhis = phis
		}
	}
	// Only genuinely loop-carried values (acc, i) should survive as non-mem Phis
	// at the outer loop header (a, b, c, d, e, f must NOT form dead Phi cycles).
	if maxHeaderPhis > 3 {
		t.Fatalf("expected <= 3 live non-mem Phis at any block, got %d:\n%s", maxHeaderPhis, fn.String())
	}
}

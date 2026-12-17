package coro

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

var parkPathCases = []string{
	"mandatory", "separate", "shared", "loopHead", "loopInside", "switchParks", "targets", "entryPark",
	"chain", "parallel", "rejoin", "cyclicJoin", "workBeforePark", "uncopiedInput", "parkPhiInput", "unreachablePark",
}

func parkPathFunction(mod llvm.Module, name string) llvm.Value {
	fn := mod.NamedFunction("main." + name)
	if name == "unreachablePark" {
		// entry -> loop(park): removing the native unwind edge leaves the deferred park unreachable.
		dp := deferPanicPass{fn: fn}
		dp.runPass()
	}
	return fn
}

func TestAnalyzeMixedBlocks(t *testing.T) {
	mod, spec := compileGoFixture(t, "parkpaths")
	var dump strings.Builder
	for _, name := range parkPathCases {
		fn := parkPathFunction(mod, name)
		needsInit := needInits(fn)
		paths := coloring.Analyze(fn, needsInit)
		rewrites, returns, fast := analyzeMixedBlocks(paths, needsInit)

		var copied, exits []string
		for block, rewrite := range rewrites {
			if rewrite.copyPrefix {
				copied = append(copied, block.Value.Name())
			}
		}
		for _, ret := range returns {
			if ret.InstructionOpcode() != llvm.Ret {
				t.Fatalf("%s: expected ret, got %s", fn.Name(), ret.String())
			}
			exits = append(exits, ret.InstructionParent().AsValue().Name())
		}
		sort.Strings(copied)
		sort.Strings(exits)
		fmt.Fprintf(&dump, "@%s prefixes=%v returns=%v fastReturn=%t\n", fn.Name(), copied, exits, fast)
	}
	if err := littest.Check(spec, dump.String(), "ANALYSIS"); err != nil {
		t.Fatalf("%v\n%s", err, dump.String())
	}
}

func TestParkPaths(t *testing.T) {
	mod, spec := compileGoFixture(t, "parkpaths")
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}

	var dump strings.Builder
	for _, name := range parkPathCases {
		fn := parkPathFunction(mod, name)
		needsInit := needInits(fn)
		paths := coloring.Analyze(fn, needsInit)
		rewrites, _, _ := analyzeMixedBlocks(paths, needsInit)
		if name == "unreachablePark" {
			dead := 0
			for _, block := range paths.Blocks {
				if block.Color != coloring.Unreachable {
					continue
				}
				bb := block.Value.AsBasicBlock()
				for i := bb.FirstInstruction(); !i.IsNil(); i = llvm.NextInstruction(i) {
					if !i.IsACallInst().IsNil() && i.CalledValue() == mod.NamedFunction("llgo.park") {
						dead++
					}
				}
			}
			fmt.Fprintf(&dump, "unreachable parks = %d\n", dead)
		}
		body, edges := genMixedPaths(paths, rewrites)
		rebuildSSA(fn, body.copies)
		fmt.Fprintf(&dump, "@%s init edges = %d\n", fn.Name(), len(edges))
		var copies []string
		for _, bb := range fn.BasicBlocks() {
			block := bb.AsValue().Name()
			if name, copied := strings.CutSuffix(block, ".first"); copied && block != "coro.first" {
				copies = append(copies, name)
			}
		}
		fmt.Fprintf(&dump, "copies = %v\n", copies)
		var incoming []string
		for _, edge := range edges {
			target := edge.term.Operand(edge.arg).AsBasicBlock()
			if strings.HasPrefix(target.AsValue().Name(), "coro.first") {
				target = target.LastInstruction().Successor(0)
			}
			if target.AsValue().Name() != "coro.entry" {
				t.Fatalf("%s: first arrival at %s bypasses init", fn.Name(), edge.site.AsValue().Name())
			}
			incoming = append(incoming, edge.term.InstructionParent().AsValue().Name()+"->"+edge.site.AsValue().Name())
		}
		sort.Strings(incoming)
		fmt.Fprintf(&dump, "first = %v\n", incoming)
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatalf("%v\n%s", err, dump.String())
	}
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "paths.txt"), []byte(dump.String()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "body.ll"), []byte(mod.String()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, dump.String(), "PATHS"); err != nil {
		t.Error(err)
	}
	if err := littest.Check(spec, mod.String(), "INPUTS"); err != nil {
		t.Error(err)
	}
}

func TestMixedReturns(t *testing.T) {
	mod, spec := compileGoFixture(t, "returns")
	source := mod.NamedFunction("main.mixed")
	fn := source.CloneFunction()
	fn.SetName("main.mixed$coro")
	original := source.String()
	dp := deferPanicPass{fn: fn}
	dp.runPass()
	if !dp.needRecolor {
		t.Fatal("rewriting an explicit panic must invalidate the original colors")
	}
	needsInit := needInits(fn)
	body := rewriteHalfColoredBody(coloring.Analyze(fn, needsInit), needsInit)
	ret := rewriteRetPass{body: body, panicReturn: dp.panicReturn}
	ret.runPass()
	rebuildSSA(fn, body.copies)
	parkPass{mod: mod, exits: []bodyExit{ret.exit}}.runPass()
	if !body.hasFastReturn {
		t.Fatal("mixed$coro lost its fast return")
	}
	if source.String() != original {
		t.Fatal("rewriting mixed$coro changed mixed")
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, fn.String(), "BODY"); err != nil {
		t.Fatal(err)
	}
}

// CoroSplit can fold an empty A.first block. Check the edges emitted by LLGo
// before running LLVM so a redundant block in "if a { park() }" is visible.
func TestMixedInitialEdges(t *testing.T) {
	mod, spec := compileGoFixture(t, "parkpaths")
	for _, name := range []string{"mixed", "distinct", "tick"} {
		fn := mod.NamedFunction("main." + name)
		needsInit := needInits(fn)
		paths := coloring.Analyze(fn, needsInit)
		dp := deferPanicPass{fn: fn}
		dp.runPass()
		if dp.panicReturn.IsNil() || dp.needRecolor {
			t.Fatalf("%s: expected a reserved panic.out with the original colors", name)
		}
		out := dp.panicReturn.InstructionParent()
		body := rewriteHalfColoredBody(paths, needsInit)
		ret := rewriteRetPass{body: body, panicReturn: dp.panicReturn}
		ret.runPass()
		if ret.exit.panicOut != out {
			t.Fatalf("%s: return lowering did not reuse the reserved panic.out", name)
		}
		rebuildSSA(fn, body.copies)
		// tick: entry → ret, with no init site → full-body lowering at entry.
		if name == "tick" && body.hasFastReturn {
			t.Fatal("entry-initialized tick retained a fast return")
		}
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "edges.ll"), []byte(mod.String()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, mod.String(), "EDGES"); err != nil {
		t.Fatal(err)
	}
}

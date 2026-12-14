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

func TestParkPaths(t *testing.T) {
	mod, spec := compileGoFixture(t, "parkpaths")
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}

	var dump strings.Builder
	for _, name := range []string{"mandatory", "separate", "shared", "loopHead", "loopInside", "switchParks", "targets", "entryPark", "chain", "parallel", "rejoin", "cyclicJoin", "workBeforePark", "uncopiedInput", "parkPhiInput", "unreachablePark"} {
		fn := mod.NamedFunction("main." + name)
		if name == "unreachablePark" {
			dp := deferPanicPass{fn: fn}
			dp.runPass()
		}
		blocks, _ := analyzeMixedBlocks(fn)
		if name == "unreachablePark" {
			dead := 0
			for _, bb := range fn.BasicBlocks() {
				if blocks[bb] != nil {
					continue
				}
				for i := bb.FirstInstruction(); !i.IsNil(); i = llvm.NextInstruction(i) {
					if !i.IsACallInst().IsNil() && i.CalledValue() == mod.NamedFunction("llgo.park") {
						dead++
					}
				}
			}
			fmt.Fprintf(&dump, "unreachable parks = %d\n", dead)
		}
		_, values, edges := genMixedPaths(fn, blocks)
		rebuildSSA(fn, values)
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

	t.Run("parallel-switch-edges", func(t *testing.T) {
		mod, spec := compileGoFixture(t, "parkpaths")
		options := llvm.NewPassBuilderOptions()
		defer options.Dispose()
		if err := mod.RunPasses("function(simplifycfg)", llvm.TargetMachine{}, options); err != nil {
			t.Fatal(err)
		}
		fn := mod.NamedFunction("main.parallelSwitch")
		before := fn.String()
		blocks, _ := analyzeMixedBlocks(fn)
		_, copies, _ := genMixedPaths(fn, blocks)
		rebuildSSA(fn, copies)
		if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
			t.Fatal(err)
		}
		actual := before + "\n" + fn.String()
		if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "switch.ll"), []byte(actual), 0644); err != nil {
			t.Fatal(err)
		}
		if err := littest.Check(spec, actual, "SWITCH"); err != nil {
			t.Error(err)
		}
	})
}

func TestMixedReturns(t *testing.T) {
	mod, spec := compileGoFixture(t, "returns")
	fn := mod.NamedFunction("main.mixed")
	dp := deferPanicPass{fn: fn}
	dp.runPass()
	exit := rewriteHalfColoredBody(fn, dp.panicOut)
	parkPass{mod: mod, exits: []bodyExit{exit}}.runPass()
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
	for _, name := range []string{"mixed", "distinct"} {
		p := rewriteBodyPass{fn: mod.NamedFunction("main." + name), color: coloring.HalfColored}
		p.runPass()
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

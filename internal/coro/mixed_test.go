package coro

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/callgraph"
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
		paths, needsInit := recolorBody(fn, coloring.Function{}, true, isBodyOperation)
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
		paths, needsInit := recolorBody(fn, coloring.Function{}, true, isBodyOperation)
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
	paths, needsInit := recolorBody(fn, coloring.Function{}, true, isBodyOperation)
	body := rewriteHalfColoredBody(paths, needsInit)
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
		paths, needsInit := recolorBody(fn, coloring.Function{}, true, isBodyOperation)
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

func TestEarlyStackStores(t *testing.T) {
	const ir = `
declare void @llgo.park(ptr)

define void @sync_store(ptr %slot) {
entry:
  %n = alloca i32, align 4
  store ptr %n, ptr %slot, align 8
  ret void
}

define void @caller(ptr %slot) {
entry:
  call void @sync_store(ptr %slot)
  ret void
}

define void @after_park(ptr %slot) {
entry:
  %n = alloca i32, align 4
  %m = alloca i32, align 4
  call void @llgo.park(ptr null)
  store ptr %n, ptr %slot, align 8
  br label %tail
tail:
  store ptr %m, ptr %slot, align 8
  ret void
}

define void @before_park(ptr %slot) {
entry:
  %n = alloca i32, align 4
  store ptr %n, ptr %slot, align 8
  call void @llgo.park(ptr null)
  ret void
}

define void @diamond(i1 %cond, ptr %slot) {
entry:
  %n = alloca i32, align 4
  br i1 %cond, label %H, label %A
H:
  br label %K
A:
  call void @llgo.park(ptr null)
  br label %K
K:
  store ptr %n, ptr %slot, align 8
  br label %M
M:
  call void @llgo.park(ptr null)
  ret void
}

define void @byval_park(ptr byval(i64) %arg, ptr %slot) {
entry:
  store ptr %arg, ptr %slot, align 8
  call void @llgo.park(ptr null)
  ret void
}
`
	path := filepath.Join(t.TempDir(), "in.ll")
	if err := os.WriteFile(path, []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	buf, err := llvm.NewMemoryBufferFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mod, err := ctx.ParseIR(buf)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Dispose()

	graph := callgraph.Build([]llvm.Module{mod})
	var analysis coloring.Analysis
	syncFn := mod.NamedFunction("sync_store")
	callerFn := mod.NamedFunction("caller")
	syncPaths := analysis.Analyze(graph.Nodes[syncFn], isBodyOperation)
	callerPaths := analysis.Analyze(graph.Nodes[callerFn], isBodyOperation)
	if syncPaths.Blocks[syncFn.EntryBasicBlock()].Color != coloring.BeforeInit {
		t.Fatalf("sync_store colored %02b, want BeforeInit", syncPaths.Blocks[syncFn.EntryBasicBlock()].Color)
	}
	if callerPaths.Blocks[callerFn.EntryBasicBlock()].Color != coloring.BeforeInit || len(callerPaths.Calls) != 0 {
		t.Fatalf("caller unexpectedly infected by sync_store: color=%02b calls=%d", callerPaths.Blocks[callerFn.EntryBasicBlock()].Color, len(callerPaths.Calls))
	}

	afterFn := mod.NamedFunction("after_park")
	if early := earlyStackStores(afterFn, isBodyOperation); len(early) != 0 {
		t.Fatalf("after_park reported %d early stores, want 0", len(early))
	}

	beforeFn := mod.NamedFunction("before_park")
	beforeEntry := beforeFn.EntryBasicBlock()
	beforeStore := llvm.NextInstruction(beforeEntry.FirstInstruction())
	beforePaths, beforeNeeds := recolorBody(beforeFn, coloring.Function{}, true, isBodyOperation)
	beforeRewrites, _, _ := analyzeMixedBlocks(beforePaths, beforeNeeds)
	if got := beforeRewrites[beforePaths.Blocks[beforeEntry]].initAt; got != beforeStore {
		t.Fatalf("before_park initAt = %v, want %v", got, beforeStore)
	}

	diamondFn := mod.NamedFunction("diamond")
	var blockK llvm.BasicBlock
	for bb := diamondFn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		if bb.AsValue().Name() == "K" {
			blockK = bb
			break
		}
	}
	diamondStep1 := coloring.Analyze(diamondFn, isBodyOperation)
	if diamondStep1.Blocks[blockK].Color != coloring.Mixed {
		t.Fatalf("diamond step 1 K color = %02b, want Mixed", diamondStep1.Blocks[blockK].Color)
	}
	diamondPaths, diamondNeeds := recolorBody(diamondFn, diamondStep1, false, isBodyOperation)
	if diamondPaths.Blocks[blockK].Color != coloring.AfterInit {
		t.Fatalf("diamond step 2 K color = %02b, want AfterInit", diamondPaths.Blocks[blockK].Color)
	}
	diamondRewrites, _, _ := analyzeMixedBlocks(diamondPaths, diamondNeeds)
	if got, want := diamondRewrites[diamondPaths.Blocks[blockK]].initAt, blockK.FirstInstruction(); got != want {
		t.Fatalf("diamond K initAt = %v, want %v", got, want)
	}

	byvalFn := mod.NamedFunction("byval_park")
	byvalEntry := byvalFn.EntryBasicBlock()
	byvalStore := byvalEntry.FirstInstruction()
	byvalPaths, byvalNeeds := recolorBody(byvalFn, coloring.Function{}, true, isBodyOperation)
	byvalRewrites, _, _ := analyzeMixedBlocks(byvalPaths, byvalNeeds)
	if got := byvalRewrites[byvalPaths.Blocks[byvalEntry]].initAt; got != byvalStore {
		t.Fatalf("byval_park initAt = %v, want %v", got, byvalStore)
	}
}

package coro

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestEmitAwait(t *testing.T) {
	mod, spec := compileGoFixture(t, "await")
	fn := mod.NamedFunction("main.caller")
	dp := deferPanicPass{fn: fn}
	dp.runPass()
	paths, needsInit := recolorBody(fn, coloring.Function{}, true, isBodyOperation)
	body := rewriteHalfColoredBody(paths, needsInit)
	ret := rewriteRetPass{body: body, panicReturn: dp.panicReturn}
	ret.runPass()
	rebuildSSA(fn, body.copies)

	site := mod.NamedFunction("llgo.await").FirstUse().User()
	child := site.Operand(0)
	next := site.InstructionParent()
	b := mod.Context().NewBuilder()
	defer b.Dispose()
	first := splitBeforePark(b, site)
	site.EraseFromParentAsInstruction()
	b.SetInsertPointAtEnd(first)
	emitAwait(b, child, ret.exit, next, llvm.BasicBlock{})
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	ir := fn.String()
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "await.ll"), []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, ir, "AWAIT"); err != nil {
		t.Fatal(err)
	}
	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	if err := mod.RunPasses("coro-early,cgscc(coro-split),function(coro-elide),coro-cleanup,verify", llvm.TargetMachine{}, opts); err != nil {
		t.Fatal(err)
	}
}

func TestExpandAwaitCall(t *testing.T) {
	mod, spec := compileGoFixture(t, "await")
	source := mod.NamedFunction("main.indirect")
	indirect := source.CloneFunction()
	indirect.SetName("main.indirect$coro")
	graph := callgraph.Build([]llvm.Module{mod})
	var analysis coloring.Analysis
	child := mod.NamedFunction("main.B")
	analysis.Analyze(graph.Nodes[child], isBodyOperation)
	for _, tt := range []struct{ name, prefix string }{{"callB", "CALL"}, {"conditional", "CONDITIONAL"}, {"indirect$coro", "INDIRECT"}} {
		t.Run(tt.name, func(t *testing.T) {
			fn := mod.NamedFunction("main." + tt.name)
			caller := graph.Nodes[fn]
			unresolved := make(map[llvm.Value]bool)
			for _, edge := range caller.Unresolved {
				if edge.Site.CalledValue().IsAInlineAsm().IsNil() {
					unresolved[edge.Site] = true
				}
			}
			paths := analysis.Analyze(caller, func(inst llvm.Value) bool {
				return unresolved[inst] || isBodyOperation(inst)
			})
			inherited := paths.Calls
			isAwaitCall := func(inst llvm.Value) bool { return inherited[inst] || unresolved[inst] }
			isSuspend := func(inst llvm.Value) bool { return isAwaitCall(inst) || isBodyOperation(inst) }
			dp := deferPanicPass{fn: fn, isAwaitCall: isAwaitCall}
			dp.runPass()
			paths, needsInit := recolorBody(fn, paths, dp.needRecolor, isSuspend)
			body := rewriteHalfColoredBody(paths, needsInit)
			ret := rewriteRetPass{body: body, panicReturn: dp.panicReturn}
			ret.runPass()
			rebuildSSA(fn, body.copies)

			calls := rewriteCallPass{fn: fn, exit: ret.exit, isAwaitCall: isAwaitCall, hasAwaitEdges: dp.hasAwaitEdges}
			calls.runPass()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			ir := fn.String()
			if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "call.ll"), []byte(ir), 0644); err != nil {
				t.Fatal(err)
			}
			if err := littest.Check(spec, ir, tt.prefix); err != nil {
				t.Fatal(err)
			}
		})
	}
	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	if err := mod.RunPasses("coro-early,cgscc(coro-split),function(coro-elide),coro-cleanup,verify", llvm.TargetMachine{}, opts); err != nil {
		t.Fatal(err)
	}
}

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
	needsInit := needInits(fn)
	body := rewriteHalfColoredBody(coloring.Analyze(fn, needsInit), needsInit)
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
	graph := callgraph.Build([]llvm.Module{mod})
	source := mod.NamedFunction("main.indirect")
	indirect := source.CloneFunction()
	indirect.SetName("main.indirect$coro")
	analysis := coloring.Analysis{Graph: graph}
	child := mod.NamedFunction("main.B")
	analysis.Analyze(graph.Nodes[child], child, needInits(child))
	for _, tt := range []struct{ name, prefix string }{{"callB", "CALL"}, {"conditional", "CONDITIONAL"}, {"indirect$coro", "INDIRECT"}} {
		t.Run(tt.name, func(t *testing.T) {
			fn := mod.NamedFunction("main." + tt.name)
			local := needInits(fn)
			caller := graph.Nodes[fn]
			if fn == indirect {
				caller = graph.Nodes[source]
			}
			paths := analysis.Analyze(caller, fn, local)
			inherited := paths.Calls
			isAwaitCall := func(inst llvm.Value) bool { return inherited[inst] }
			dp := deferPanicPass{fn: fn, isAwaitCall: isAwaitCall}
			dp.runPass()
			needsInit := func(inst llvm.Value) bool { return inherited[inst] || local(inst) }
			if dp.needRecolor {
				local = needInits(fn)
				paths = analysis.Analyze(caller, fn, local)
				inherited = paths.Calls
			}
			body := rewriteHalfColoredBody(paths, needsInit)
			ret := rewriteRetPass{body: body, panicReturn: dp.panicReturn}
			ret.runPass()
			rebuildSSA(fn, body.copies)

			calls := rewriteCallPass{fn: fn, exit: ret.exit, isAwaitCall: isAwaitCall, hasAwaitEdges: dp.hasAwaitEdges}
			if err := calls.runPass(); err != nil {
				t.Fatal(err)
			}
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

// Package coro lowers stackless goroutines after C ABI lowering.
package coro

import (
	"fmt"
	"sync"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

type pass interface {
	runPass()
}

// Coro collects the post-CABI modules of one program.
type Coro struct {
	TargetABI string // For example, riscv32 with ilp32e uses x6 for the handoff.
	mu        sync.Mutex
	mods      []llvm.Module
}

// New creates a coroutine pipeline for one program.
func New() *Coro {
	return &Coro{}
}

// Collect retains a module until Transform. Package workers may call it concurrently.
func (c *Coro) Collect(mod llvm.Module) {
	c.mu.Lock()
	c.mods = append(c.mods, mod)
	c.mu.Unlock()
}

// Transform visits functions in call graph order across the collected modules.
// For example, a go statement in q can reach p.F in another LLVM context.
func (c *Coro) Transform() error {
	graph := callgraph.Build(c.mods)
	dual := dualPass{graph: graph, goRoots: goroutineRoots(graph)}
	targets := dual.runPass()

	// p.F and its available_externally copy share a node. Each definition
	// supplies the prototype in its own LLVM module.
	definitions := make(map[*callgraph.Node][]llvm.Value)
	symbols := make(map[llvm.Value]string)
	for fn, node := range graph.Nodes {
		if target, ok := targets[node]; ok && target.symbol != fn.Name() {
			symbols[fn] = target.symbol
		}
		if !fn.IsDeclaration() {
			definitions[node] = append(definitions[node], fn)
		}
	}
	exits := make(map[llvm.Module][]bodyExit)
	var rewriteErr error
	analysis := coloring.Analysis{Graph: graph}
	seen := make(map[bodyTarget]bool)
	visitSCCs(graph, func(node *callgraph.Node) {
		target, ok := targets[node]
		if !ok || seen[target] || rewriteErr != nil {
			return
		}
		// A call to Read and a direct call to Read$coro can select the same body.
		seen[target] = true
		for _, source := range definitions[target.source] {
			if hasMustTailCall(source) {
				continue
			}
			fn := source
			mod := source.GlobalParent()
			if source.Name() != target.symbol {
				fn = source.CloneFunction()
				if decl := mod.NamedFunction(target.symbol); !decl.IsNil() && decl.IsDeclaration() {
					decl.ReplaceAllUsesWith(fn)
					decl.EraseFromParentAsFunction()
				}
				fn.SetName(target.symbol)
				if sp := fn.Subprogram(); !sp.IsNil() && sp != source.Subprogram() {
					sp.SetSubprogramLinkageName(target.symbol)
				}
			}

			localInit := needInits(fn)
			paths := analysis.Analyze(node, fn, localInit)
			calls := paths.Calls
			isAwaitCall := func(inst llvm.Value) bool { return calls[inst] }
			needsInit := func(inst llvm.Value) bool { return isAwaitCall(inst) || localInit(inst) }
			// entry(01) -> return(01), orphan(00): the body can stay ordinary.
			var color coloring.Color
			for _, block := range paths.Blocks {
				color |= block.Color
			}
			if color == coloring.BeforeInit {
				continue
			}

			dp := deferPanicPass{fn: fn, isAwaitCall: isAwaitCall}
			dp.runPass()
			// park/bypass -> rethrow -> panic.out: the new exit inherits Mixed.
			if dp.needRecolor {
				localInit = needInits(fn)
				paths = analysis.Analyze(node, fn, localInit)
				calls = paths.Calls
			}
			body := rewriteBodyPass{paths: paths, needsInit: needsInit}
			body.runPass()
			ret := rewriteRetPass{body: body.result, panicReturn: dp.panicReturn}
			ret.runPass()
			rebuildSSA(fn, body.result.copies)
			rc := rewriteCallPass{
				fn: fn, exit: ret.exit, isAwaitCall: isAwaitCall,
				hasAwaitEdges: dp.hasAwaitEdges, symbols: symbols, abi: c.TargetABI,
			}
			if err := rc.runPass(); err != nil {
				rewriteErr = fmt.Errorf("rewrite calls in %s: %w", fn.Name(), err)
				return
			}
			exits[mod] = append(exits[mod], ret.exit)
		}
	})
	if rewriteErr != nil {
		return rewriteErr
	}

	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	for _, mod := range c.mods {
		parkPass{mod: mod, exits: exits[mod]}.runPass()
		if err := mod.RunPasses("coro-early,cgscc(coro-split)", llvm.TargetMachine{}, opts); err != nil {
			return fmt.Errorf("split coroutines: %w", err)
		}
		rewriteResumes(mod)
		if err := mod.RunPasses("function(coro-elide),coro-cleanup", llvm.TargetMachine{}, opts); err != nil {
			return fmt.Errorf("clean up coroutines: %w", err)
		}
	}
	return nil
}

// A musttail call owns its ret. Both passes must skip that body until tail
// forwarding across a suspension is supported: park → musttail f() → ret.
func hasMustTailCall(fn llvm.Value) bool {
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.InstructionOpcode() == llvm.Call && inst.TailCallKind() == llvm.TailCallKindMustTail {
				return true
			}
		}
	}
	return false
}

func rewriteResumes(mod llvm.Module) {
	// TODO: Use each cloned result marker to type the resume and its callers.
	// For example, an sret result already has a destination and keeps its void resume.
}

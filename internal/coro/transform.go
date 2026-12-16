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
	mu   sync.Mutex
	mods []llvm.Module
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
	for fn, node := range graph.Nodes {
		if !fn.IsDeclaration() {
			definitions[node] = append(definitions[node], fn)
		}
	}
	exits := make(map[llvm.Module][]bodyExit)
	seen := make(map[bodyTarget]bool)
	visitSCCs(graph, func(node *callgraph.Node) {
		target, ok := targets[node]
		if !ok || seen[target] {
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

			needsInit := needInits(fn)
			paths := coloring.Analyze(fn, needsInit)
			// entry(01) -> return(01), orphan(00): the body can stay ordinary.
			var color coloring.Color
			for _, block := range paths.Blocks {
				color |= block.Color
			}
			if color == coloring.BeforeInit {
				continue
			}

			dp := deferPanicPass{fn: fn}
			dp.runPass()
			// park/bypass -> rethrow -> panic.out: the new exit inherits Mixed.
			if !dp.panicOut.IsNil() {
				needsInit = needInits(fn)
				paths = coloring.Analyze(fn, needsInit)
			}
			body := rewriteBodyPass{paths: paths, needsInit: needsInit}
			body.runPass()
			ret := rewriteRetPass{body: body.result}
			ret.runPass()
			dp.publishPanicMarker(body.result.handle, ret.exit)
			rebuildSSA(fn, body.result.copies)
			exits[mod] = append(exits[mod], ret.exit)
		}
	})

	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	for _, mod := range c.mods {
		// TODO: rewriteCall should expand calls before splitting. For example,
		// a coroutine caller must await a child that hands back a handle.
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

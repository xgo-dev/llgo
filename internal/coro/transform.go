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

// Transform analyzes the collected modules together before lowering any body.
// For example, a go statement in q can reach p.F in another LLVM context.
func (c *Coro) Transform() error {
	graph := callgraph.Build(c.mods)
	roots := goroutineRoots(graph)
	var analysis coloring.Analysis
	var order []*callgraph.Node
	visitSCCs(graph, func(nodes []*callgraph.Node) {
		for _, node := range nodes {
			analysis.Analyze(node, callNeedsInit(node))
		}
		order = append(order, nodes...)
	})
	targets := make(map[llvm.Value]bodyTarget)
	dualPass{graph: graph, roots: roots, analysis: &analysis, targets: targets}.runPass()

	// p.F and an available_externally definition in q share a node. Lower
	// each selected body in that node's turn, using its own LLVM context.
	definitions := make(map[*callgraph.Node][]llvm.Value)
	for fn := range targets {
		node := graph.Nodes[fn]
		definitions[node] = append(definitions[node], fn)
	}
	exits := make(map[llvm.Module][]bodyExit)
	for _, node := range order {
		for _, fn := range definitions[node] {
			target := targets[fn]
			// ordinary caller → f        coroutine caller → f$coro
			// Materialize f$coro before either pass rewrites the selected body.
			if target.value.IsDeclaration() {
				name := target.value.Name()
				clone := fn.CloneFunction()
				target.value.ReplaceAllUsesWith(clone)
				target.value.EraseFromParentAsFunction()
				clone.SetName(name)
				if sp := clone.Subprogram(); !sp.IsNil() && sp != fn.Subprogram() {
					sp.SetSubprogramLinkageName(name)
				}
				target.value = clone
				targets[fn] = target
			}
			if hasMustTailCall(target.value) {
				continue
			}
			dp := deferPanicPass{fn: target.value}
			dp.runPass()
			paths := target.paths
			if !dp.panicOut.IsNil() || paths.Value != target.value {
				// A newly created panic.out or a cloned body has its own CFG.
				paths = coloring.Function{}
			}
			body := rewriteBodyPass{fn: target.value, paths: paths, handwritten: target.handwritten}
			body.runPass()
			target.hasFastReturn = body.result.hasFastReturn
			targets[fn] = target
			ret := rewriteRetPass{body: body.result, panicOut: dp.panicOut}
			ret.runPass()
			// K.fast: ret %v | K -> final: phi [%v, K]. Repair both uses on the final CFG.
			rebuildSSA(target.value, body.result.copies)
			mod := fn.GlobalParent()
			exits[mod] = append(exits[mod], ret.exit)
		}
	}

	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	for _, mod := range c.mods {
		// TODO: rewriteCall should expand calls before splitting. For example,
		// a coroutine caller must await a child that hands back a handle.
		parkPass{mod: mod, exits: exits[mod]}.runPass()
		if err := mod.RunPasses("coro-early,function(simplifycfg,instcombine<no-verify-fixpoint>),cgscc(coro-split)", llvm.TargetMachine{}, opts); err != nil {
			return fmt.Errorf("split coroutines: %w", err)
		}
		rewriteResumes(mod)
		if err := mod.RunPasses("function(coro-elide),coro-cleanup", llvm.TargetMachine{}, opts); err != nil {
			return fmt.Errorf("clean up coroutines: %w", err)
		}
	}
	return nil
}

// A -> call %f -> {B, unknown}
// The unknown target makes the call a candidate even when B is ordinary.
func callNeedsInit(node *callgraph.Node) func(llvm.Value) bool {
	sites := make(map[llvm.Value]bool)
	for _, edge := range node.Unresolved {
		sites[edge.Site] = true
	}
	for _, edge := range node.Out {
		fn := edge.Callee.Func
		if isBodyCallee(fn) || (fn.IsDeclaration() && fn.Name() != "llgo.ready") {
			sites[edge.Site] = true
		}
	}
	return func(inst llvm.Value) bool { return sites[inst] }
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

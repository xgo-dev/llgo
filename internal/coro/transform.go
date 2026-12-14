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
	Colors map[llvm.Value]coloring.Color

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
	colors := coloring.Analyze(graph)
	targets := make(map[llvm.Value]bodyTarget)
	dualPass{graph: graph, roots: roots, colors: colors, targets: targets}.runPass()

	// Transform visits the actual definition in each module. For example,
	// p.F and an available_externally copy in q share a graph node.
	c.Colors = make(map[llvm.Value]coloring.Color, len(graph.Nodes))
	for fn, node := range graph.Nodes {
		c.Colors[fn] = colors[node]
	}

	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	for _, mod := range c.mods {
		var exits []bodyExit
		for fn, target := range targets {
			color := c.Colors[fn]
			if fn.GlobalParent() != mod || color&coloring.Colored == 0 {
				continue
			}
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
			body := rewriteBodyPass{fn: target.value, color: color, panicOut: dp.panicOut}
			body.runPass()
			if !body.exit.block.IsNil() {
				exits = append(exits, body.exit)
			}
		}
		// TODO: rewriteCall should expand calls before splitting. For example,
		// a coroutine caller must await a child that hands back a handle.
		parkPass{mod: mod, exits: exits}.runPass()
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

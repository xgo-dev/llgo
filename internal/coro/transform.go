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

type passContext struct {
	roots  []*callgraph.Node
	colors map[*callgraph.Node]coloring.Color
	calls  map[*callgraph.Node]Call
}

// Coro collects the post-CABI modules of one program.
type Coro struct {
	Colors map[llvm.Value]coloring.Color
	Calls  map[llvm.Value]Call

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

// Mark analyzes the collected modules together. A go statement in q can mark
// calls inside p.F even when the two packages use separate LLVM contexts.
func (c *Coro) Mark() {
	graph := callgraph.Build(c.mods)
	roots := goroutineRoots(graph)
	colors := coloring.Analyze(graph)
	calls := make(map[*callgraph.Node]Call, len(colors))
	newMarkCallPass(passContext{roots: roots, colors: colors, calls: calls}).runPass()

	// Transform visits the actual definition in each module. For example,
	// p.F and an available_externally copy in q share a graph node.
	c.Colors = make(map[llvm.Value]coloring.Color, len(graph.Nodes))
	c.Calls = make(map[llvm.Value]Call, len(graph.Nodes))
	for fn, node := range graph.Nodes {
		c.Colors[fn] = colors[node]
		c.Calls[fn] = calls[node]
	}
}

// Transform lowers the collected modules after Mark.
func (c *Coro) Transform() error {
	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	for _, mod := range c.mods {
		rewriteBodies(mod, c.Colors)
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

func rewriteBodies(mod llvm.Module, colors map[llvm.Value]coloring.Color) {
	// TODO: Lower colored bodies and awaits, marking direct results before final suspend.
}

func rewriteResumes(mod llvm.Module) {
	// TODO: Use each cloned result marker to type the resume and its callers.
	// For example, an sret result already has a destination and keeps its void resume.
}

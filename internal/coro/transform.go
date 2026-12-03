// Package coro lowers stackless goroutines after C ABI lowering.
package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

// Transform runs the coroutine pipeline on mod in place.
func Transform(mod llvm.Module) error {
	rewriteBodies(mod, coloring.Analyze(callgraph.Build(mod)))

	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	if err := mod.RunPasses("coro-early,cgscc(coro-split)", llvm.TargetMachine{}, opts); err != nil {
		return fmt.Errorf("split coroutines: %w", err)
	}
	rewriteResumes(mod)
	if err := mod.RunPasses("function(coro-elide),coro-cleanup", llvm.TargetMachine{}, opts); err != nil {
		return fmt.Errorf("clean up coroutines: %w", err)
	}
	return nil
}

func rewriteBodies(mod llvm.Module, colors map[*callgraph.Node]coloring.Color) {
	// TODO: Lower colored bodies and awaits, marking direct results before final suspend.
}

func rewriteResumes(mod llvm.Module) {
	// TODO: Use each cloned result marker to type the resume and its callers.
	// For example, an sret result already has a destination and keeps its void resume.
}

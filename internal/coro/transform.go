// Package coro lowers stackless goroutines after C ABI lowering.
package coro

import (
	"fmt"
	"strings"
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

type selectedTargets struct {
	graph       *callgraph.Graph
	coroFuncs   map[llvm.Value]bool
	clones      map[string]string
	handwritten map[string]bool
}

// f = phi [plain, L], [unknown, R] -> f(): the R edge alone requires
// checking the handoff, both for await and for block_on.
func unresolvedCalls(node *callgraph.Node) map[llvm.Value]bool {
	unresolved := make(map[llvm.Value]bool)
	for _, edge := range node.Unresolved {
		if edge.Site.CalledValue().IsAInlineAsm().IsNil() {
			unresolved[edge.Site] = true
		}
	}
	return unresolved
}

func analyzeCoroNode(analysis *coloring.Analysis, node *callgraph.Node) (coloring.Function, map[llvm.Value]bool) {
	unresolved := unresolvedCalls(node)
	paths := analysis.Analyze(node, func(inst llvm.Value) bool {
		return unresolved[inst] || isBodyOperation(inst)
	})
	return paths, unresolved
}

func (c *Coro) selectTargets() selectedTargets {
	graph := callgraph.Build(c.mods)
	tables, methods := collectInterfaceTables(c.mods, graph)
	dual := dualPass{graph: graph, goRoots: goroutineRoots(graph), interfaceRoots: methods}
	tc := targetCallPass{
		mods:    c.mods,
		graph:   graph,
		targets: dual.runPass(),
		tables:  tables,
	}
	tc.runPass()
	if tc.changed {
		graph = callgraph.Build(c.mods)
		goroutineRoots(graph)
	}
	return selectedTargets{
		graph:       graph,
		coroFuncs:   tc.coroFuncs,
		clones:      tc.clones,
		handwritten: tc.handwritten,
	}
}

// Transform visits functions in call graph order across the collected modules.
// For example, a go statement in q can reach p.F in another LLVM context.
func (c *Coro) Transform() error {
	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	// entry -> body, orphan -> AssertNilDeref: drop the orphan before
	// building call edges. Keep named blocks such as __llgo_defer_init.
	for _, mod := range c.mods {
		if err := mod.RunPasses("function(unreachableblockelim)", llvm.TargetMachine{}, opts); err != nil {
			return fmt.Errorf("remove unreachable blocks before coroutine analysis: %w", err)
		}
		captureReflectHandoffs(mod)
	}

	selected := c.selectTargets()
	graph := selected.graph

	// p.F$coro and its available_externally copy share a node. Each definition
	// supplies the prototype in its own LLVM module.
	definitions := make(map[*callgraph.Node][]llvm.Value)
	for _, mod := range c.mods {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			if selected.coroFuncs[fn] {
				if node := graph.Nodes[fn]; node != nil {
					definitions[node] = append(definitions[node], fn)
				}
			}
		}
	}
	var analysis coloring.Analysis
	pathsByNode := make(map[*callgraph.Node]coloring.Function)
	awaitsByFunc := make(map[llvm.Value]map[llvm.Value]bool)
	colored := make(map[*callgraph.Node]bool)
	analyze := func(node *callgraph.Node) {
		nodePaths, unresolved := analyzeCoroNode(&analysis, node)
		// entry(01) -> return(01), orphan(00): the body can stay ordinary.
		var color coloring.Color
		for _, block := range nodePaths.Blocks {
			color |= block.Color
		}
		if color == coloring.BeforeInit {
			return
		}
		colored[node] = true
		pathsByNode[node] = nodePaths
		// p.F -> panicBounds, q's copy of p.F -> panicBounds.
		// Rewriting p.F may free a call whose address q reuses for coro.id.
		// Partition live sites by definition before rewriting either body.
		for _, sites := range []map[llvm.Value]bool{nodePaths.Calls, unresolved} {
			for site := range sites {
				fn := site.InstructionParent().Parent()
				if awaitsByFunc[fn] == nil {
					awaitsByFunc[fn] = make(map[llvm.Value]bool)
				}
				awaitsByFunc[fn][site] = true
			}
		}
	}
	var order, remaining []*callgraph.Node
	visitSCCs(graph, func(node *callgraph.Node) {
		if len(definitions[node]) == 0 {
			remaining = append(remaining, node)
			return
		}
		analyze(node)
		if colored[node] {
			order = append(order, node)
		}
	})

	pruneClonePass{
		mods:        c.mods,
		graph:       graph,
		clones:      selected.clones,
		handwritten: selected.handwritten,
		colored:     colored,
	}.runPass()

	exits := make(map[llvm.Module][]bodyExit)
	rewrite := func(node *callgraph.Node) {
		nodePaths := pathsByNode[node]
		for _, fn := range definitions[node] {
			mod := fn.GlobalParent()
			calls := awaitsByFunc[fn]
			// ffi -> llgo.await(H) -> unpack: the marker is a declaration,
			// so it has no colored callee to put it in Calls.
			await := mod.NamedFunction("llgo.await")
			isAwaitCall := func(inst llvm.Value) bool {
				return calls[inst] ||
					(inst.InstructionOpcode() == llvm.Call && inst.CalledValue() == await)
			}
			isSuspend := func(inst llvm.Value) bool { return isAwaitCall(inst) || isBodyOperation(inst) }
			removeSuspendedStackRestores(fn, isAwaitCall)
			dp := deferPanicPass{fn: fn, isAwaitCall: isAwaitCall}
			dp.runPass()
			// park/bypass -> rethrow -> panic.out: the new exit inherits Mixed.
			paths, needsInit := recolorBody(fn, nodePaths, fn != node.Func || dp.needRecolor, isSuspend)
			body := rewriteBodyPass{paths: paths, needsInit: needsInit}
			body.runPass()
			ret := rewriteRetPass{body: body.result, panicReturn: dp.panicReturn}
			ret.runPass()
			rebuildSSA(fn, body.result.copies)
			rc := rewriteCallPass{
				fn: fn, exit: ret.exit, isAwaitCall: isAwaitCall,
				hasAwaitEdges: dp.hasAwaitEdges,
			}
			rc.runPass()
			exits[mod] = append(exits[mod], ret.exit)
		}
	}

	for _, node := range order {
		rewrite(node)
	}

	// tRunner -> fn(t) ... F -> G -> park: the indirect edge can be
	// missing. Process G before F, without reanalyzing the first batch.
	for _, mod := range c.mods {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			if fn.IsDeclaration() || selected.coroFuncs[fn] {
				continue
			}
			name := fn.Name()
			// Ordinary D must keep its body when dualPass selected D$coro.
			if _, dual := selected.clones[name+"$coro"]; dual || selected.handwritten[name+"$coro"] {
				continue
			}
			if name == runtimePrefix+"runCoroG" || isDeferPanicTarget(strings.TrimSuffix(name, "$coro")) ||
				!fn.GetStringAttributeAtIndex(-1, "llgo.nocoro").IsNil() || hasMustTailCall(fn) {
				continue
			}
			node := graph.Nodes[fn]
			definitions[node] = append(definitions[node], fn)
		}
	}
	for _, node := range remaining {
		if len(definitions[node]) == 0 {
			continue
		}
		analyze(node)
		if colored[node] {
			rewrite(node)
		}
	}
	rewriteBlockingCalls(c.mods, graph, colored)

	for _, mod := range c.mods {
		parkPass{mod: mod, exits: exits[mod]}.runPass()
		lowerScheduler(mod)
		ramps := make([]llvm.Value, 0, len(exits[mod]))
		for _, exit := range exits[mod] {
			fn := exit.block.Parent()
			ramps = append(ramps, fn)
			emitHandoff(exit)
		}
		if err := mod.RunPasses("coro-early,cgscc(coro-split)", llvm.TargetMachine{}, opts); err != nil {
			return fmt.Errorf("split coroutines: %w", err)
		}
		if err := rewriteResumes(mod, ramps, opts); err != nil {
			return fmt.Errorf("remove unreachable blocks after resume rewriting: %w", err)
		}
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

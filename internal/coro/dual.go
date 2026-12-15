package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

// Call records the calling environments that can reach a function.
type Call uint8

const (
	noCalls       Call = 0b00
	normalCall    Call = 0b01
	coroutineCall Call = 0b10
	bothCalls          = normalCall | coroutineCall
)

// IsDual reports whether both environments reach the function, as in f(); go f().
func (c Call) IsDual() bool { return c == bothCalls }

type bodyTarget struct {
	value         llvm.Value
	call          Call
	paths         coloring.Function
	handwritten   bool
	hasFastReturn bool // A reachable return in this body can bypass coro.begin.
}

type dualPass struct {
	graph    *callgraph.Graph
	roots    []*callgraph.Node
	analysis *coloring.Analysis
	targets  map[llvm.Value]bodyTarget
}

// Only an operation in this definition establishes a local suspension point.
// Calling leaf(), even if leaf contains a panic, leaves the caller to rewriteCall.
func hasBodyOperation(paths coloring.Function) bool {
	for _, block := range paths.Blocks {
		if block.Color&coloring.AfterInit == 0 {
			continue
		}
		bb := block.Value.AsBasicBlock()
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if isBodyOperation(inst) {
				return true
			}
		}
	}
	return false
}

func isBodyOperation(inst llvm.Value) bool {
	switch inst.InstructionOpcode() {
	case llvm.Call, llvm.Invoke, llvm.CallBr:
		if callee := inst.CalledValue().IsAFunction(); !callee.IsNil() {
			return isBodyCallee(callee)
		}
	}
	return false
}

func isBodyCallee(callee llvm.Value) bool {
	switch callee.Name() {
	case "llgo.await", "llgo.park", runtimePrefix + "gopark", runtimePrefix + "Panic", runtimePrefix + "Panic$coro",
		runtimePrefix + "PanicIndex", runtimePrefix + "PanicIndexU",
		runtimePrefix + "PanicExtendIndex", runtimePrefix + "PanicExtendIndexU":
		return true
	}
	return false
}

func (p dualPass) runPass() {
	const suffix = "$coro"
	type entry struct {
		fn   *callgraph.Node
		coro bool
	}
	var work []entry
	for _, root := range p.roots {
		work = append(work, entry{root, true})
	}
	replacements := make(map[*callgraph.Node]*callgraph.Node)
	handwritten := make(map[*callgraph.Node]bool)
	for value, fn := range p.graph.Nodes {
		mod := value.GlobalParent()
		if name, ok := strings.CutSuffix(value.Name(), suffix); ok && !fn.Func.IsDeclaration() {
			if original := p.graph.Nodes[mod.NamedFunction(name)]; original != nil {
				replacements[original] = fn
				handwritten[fn] = true
				work = append(work, entry{fn, true})
			}
		}
		if value == fn.Func && (value.Name() == "main.main" || value.Name() == "main.init") {
			work = append(work, entry{fn, false})
		}
	}

	// With a supplied read$coro, the two roots visit different definitions:
	//
	//     main.main → read      → wait     used[{wait, false}]
	//     go worker → read$coro → park     used[{park, true}]
	used := make(map[entry]bool)
	for len(work) > 0 {
		i := len(work) - 1
		e := work[i]
		work = work[:i]
		if replacement := replacements[e.fn]; e.coro && replacement != nil {
			e.fn = replacement
		}
		if !e.fn.Func.GetStringAttributeAtIndex(-1, "llgo.nocoro").IsNil() {
			e.coro = false
		}
		if used[e] {
			continue
		}
		used[e] = true
		for _, call := range e.fn.Out {
			if call.Callee.Func.Name() != newProc {
				work = append(work, entry{call.Callee, e.coro})
			}
		}
	}

	// For f with a local park and no supplied f$coro, the visits select a body:
	//
	//     go worker → f                   targets[f] = {f,      coroutineCall}
	//     go worker → f AND main.main → f  targets[f] = {f$coro, bothCalls}
	//
	// Transform fills the declaration before running the per-function passes.
	for fn, node := range p.graph.Nodes {
		if fn.IsDeclaration() || !used[entry{node, true}] || replacements[node] != nil ||
			!fn.GetStringAttributeAtIndex(-1, "llgo.nocoro").IsNil() {
			continue
		}
		target := bodyTarget{value: fn, call: coroutineCall, handwritten: handwritten[node]}
		if used[entry{node, false}] {
			target.call |= normalCall
		}
		if !target.handwritten {
			if node.Func == fn {
				target.paths = p.analysis.Analyze(node, callNeedsInit(node))
			} else {
				target.paths = coloring.Analyze(fn, needInits(fn))
			}
			if !hasBodyOperation(target.paths) {
				continue
			}
			if target.call.IsDual() {
				mod := fn.GlobalParent()
				dest := mod.NamedFunction(fn.Name() + suffix)
				if dest.IsNil() {
					dest = llvm.AddFunction(mod, fn.Name()+suffix, fn.GlobalValueType())
					dest.SetFunctionCallConv(fn.FunctionCallConv())
					for index := range fn.ParamsCount() + 1 {
						for _, attr := range fn.GetAttributesAtIndex(index) {
							dest.AddAttributeAtIndex(index, attr)
						}
					}
				}
				target.value = dest
			}
		}
		p.targets[fn] = target
	}
}

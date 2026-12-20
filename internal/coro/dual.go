package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llvm"
)

// Call is a bit set of ordinary and coroutine calling environments.
type Call uint8

const (
	noCalls       Call = 0b00
	normalCall    Call = 0b01
	coroutineCall Call = 0b10
	bothCalls          = normalCall | coroutineCall
)

// IsDual reports whether both environment bits are set.
func (c Call) IsDual() bool { return c == bothCalls }

type dualPass struct {
	graph          *callgraph.Graph
	goRoots        []*callgraph.Node
	interfaceRoots map[*callgraph.Node]bool
}

// queue <- {F, env} ... worker -> fn(env) -> Read
// The queue hides the edge to F. LLGo marks its environment parameter
// (possibly after sret), unlike a raw C callback with a pointer argument.
func closureEntry(fn llvm.Value) bool {
	for i := 1; i <= min(fn.ParamsCount(), 2); i++ {
		if !fn.GetEnumAttributeAtIndex(i, llvm.AttributeKindID("swiftself")).IsNil() ||
			!fn.GetEnumAttributeAtIndex(i, llvm.AttributeKindID("nest")).IsNil() {
			return true
		}
	}
	return false
}

// Keys are callees in the input graph. For go W -> B, targets[B] gives
// the source definition and output symbol; an ordinary-only F has no entry.
func (p *dualPass) runPass() map[*callgraph.Node]bodyTarget {
	reached, targets := p.selectImplementations()
	collectDualTargets(reached, targets)
	return targets
}

// main -> read | go W -> read: walk read for main and read$coro for W.
// targets[read].source = read$coro; W.Out still describes its original IR.
func (p *dualPass) selectImplementations() (map[*callgraph.Node]Call, map[*callgraph.Node]bodyTarget) {
	written := make(map[*callgraph.Node]*callgraph.Node)
	supplied := make(map[string]*callgraph.Node)
	for fn, node := range p.graph.Nodes {
		name, ok := strings.CutSuffix(fn.Name(), "$coro")
		if !ok || fn != node.Func || fn.IsDeclaration() || isDeferPanicTarget(name) {
			continue
		}
		if source := p.graph.Nodes[fn.GlobalParent().NamedFunction(name)]; source != nil {
			written[source] = node
		} else if fn.Linkage() != llvm.InternalLinkage && fn.Linkage() != llvm.PrivateLinkage {
			supplied[name] = node
		}
	}
	for fn, node := range p.graph.Nodes {
		if impl := supplied[fn.Name()]; impl != nil && fn == node.Func &&
			fn.Linkage() != llvm.InternalLinkage && fn.Linkage() != llvm.PrivateLinkage {
			written[node] = impl
		}
	}

	// main -> B -> D -> read         go W -> B -> D -> read$coro
	// Both visits must pass B: the first different target is inside D.
	type visit struct {
		node *callgraph.Node
		call Call
	}
	var work []visit
	entries := make(map[*callgraph.Node]bool)
	for _, root := range p.goRoots {
		entries[root] = true
		work = append(work, visit{root, coroutineCall})
	}
	// go W -> itab[i] ... Read -> wait. The missing edge starts a
	// coroutine visit at Read, which can still be an ordinary root.
	for method := range p.interfaceRoots {
		work = append(work, visit{method, coroutineCall})
	}
	for _, impl := range written {
		entries[impl] = true
	}
	for fn, n := range p.graph.Nodes {
		if fn != n.Func || fn.IsDeclaration() || entries[n] {
			continue
		}
		// queue -> F(env) and an ordinary entry can reach the same F.
		// A missing incoming edge must not erase either calling environment.
		if closureEntry(fn) {
			work = append(work, visit{n, coroutineCall})
		}
		if len(n.In) == 0 {
			work = append(work, visit{n, normalCall})
		}
	}
	reached := make(map[*callgraph.Node]Call)
	targets := make(map[*callgraph.Node]bodyTarget)
	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		if v.call == coroutineCall {
			callee := v.node
			if impl := written[v.node]; impl != nil {
				v.node = impl
			}
			if isDeferPanicTarget(callee.Func.Name()) || !v.node.Func.GetStringAttributeAtIndex(-1, "llgo.nocoro").IsNil() {
				v.call = normalCall
			} else if !v.node.Func.IsDeclaration() {
				targets[callee] = bodyTarget{source: v.node, symbol: v.node.Func.Name()}
			}
		}
		if reached[v.node]&v.call != 0 {
			continue
		}
		reached[v.node] |= v.call
		for _, edge := range v.node.Out {
			if edge.Callee.Func.Name() != newProc {
				work = append(work, visit{edge.Callee, v.call})
			}
		}
	}

	return reached, targets
}

// B -> D -> read: a handwritten read$coro makes dual callers D and B
// select different callees. Their derived targets refer back to D and B.
func collectDualTargets(reached map[*callgraph.Node]Call, targets map[*callgraph.Node]bodyTarget) {
	dual := make(map[*callgraph.Node]bool)
	var different []*callgraph.Node
	for callee, target := range targets {
		if target.source != callee {
			different = append(different, callee)
		}
	}
	for len(different) > 0 {
		n := different[len(different)-1]
		different = different[:len(different)-1]
		if n.Func.Name() == newProc {
			continue
		}
		for _, edge := range n.In {
			caller := edge.Caller
			if reached[caller].IsDual() && !dual[caller] {
				dual[caller] = true
				different = append(different, caller)
			}
		}
	}

	// X -> B -> C, go W -> B: only X -> B crosses into shared code.
	// If X also escapes as {X, env}, X -> B is still an ordinary root
	// edge. Keep that boundary without splitting every edge below B.
	for n, call := range reached {
		ordinaryClosureRoot := call.IsDual() && len(n.In) == 0 && closureEntry(n.Func)
		if call != normalCall && !ordinaryClosureRoot {
			continue
		}
		for _, edge := range n.Out {
			to := edge.Callee
			if reached[to].IsDual() && !to.Func.IsDeclaration() {
				dual[to] = true
			}
		}
	}
	for source := range dual {
		target := targets[source]
		if target.source != source {
			continue
		}
		target.symbol = source.Func.Name() + "$coro"
		targets[source] = target
	}
}

type bodyTarget struct {
	source *callgraph.Node // Definition supplying the body and post-CABI prototype.
	symbol string          // Output symbol in that definition's module.
}

func isDeferPanicTarget(name string) bool {
	return name == runtimePrefix+"Panic" || name == runtimePrefix+"Rethrow"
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

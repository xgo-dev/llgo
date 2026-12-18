// Package coloring tracks coroutine initialization along LLVM control flow.
package coloring

import (
	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llvm"
)

// Color describes the paths reaching the end of a basic block.
type Color uint8

const (
	Unreachable Color = 0b00
	BeforeInit  Color = 0b01
	AfterInit   Color = 0b10
	Mixed       Color = 0b11
)

type Block struct {
	Value llvm.Value
	Preds []*Block
	Succs []*Block
	Color Color
}

// Function indexes the colors and CFG edges observed during analysis.
type Function struct {
	Value  llvm.Value
	Blocks map[llvm.BasicBlock]*Block
	Calls  map[llvm.Value]bool // Calls with a potentially suspending target, including unresolved alternatives.
}

// Analyze computes the exit color of each block. On a block's first visit it
// evaluates needInits in instruction order through the first match.
//
//	entry -> A(park) -> K <- H <- entry
//	A = AfterInit, H = BeforeInit, K = Mixed. An orphan stays Unreachable.
func Analyze(fn llvm.Value, needInits func(llvm.Value) bool) Function {
	result := Function{Value: fn}
	if fn.FirstBasicBlock().IsNil() {
		return result
	}

	// entry -> K <- orphan: Blocks[orphan].Color = Unreachable, K.Preds = [entry].
	result.Blocks = make(map[llvm.BasicBlock]*Block)
	in := make(map[*Block]Color)
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		block := &Block{Value: bb.AsValue()}
		result.Blocks[bb] = block
		in[block] = Unreachable
	}

	entry := result.Blocks[fn.EntryBasicBlock()]
	in[entry] = BeforeInit
	work := []*Block{entry}
	for len(work) > 0 {
		block := work[len(work)-1]
		work = work[:len(work)-1]
		out, tracksInput := in[block]
		if !tracksInput {
			continue
		}
		if block.Color == Unreachable {
			bb := block.Value.AsBasicBlock()
			if needInits != nil {
				for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
					if needInits(inst) {
						// H -> B(park) -> H: OUT[B] stays 10 for every
						// input, including arrivals already on the worklist.
						out = AfterInit
						delete(in, block)
						break
					}
				}
			}
			term := bb.LastInstruction()
			for i := range term.SuccessorsCount() {
				succ := result.Blocks[term.Successor(i)]
				block.Succs = append(block.Succs, succ)
				succ.Preds = append(succ.Preds, block)
			}
		}

		if out == block.Color {
			continue
		}
		block.Color = out
		for _, succ := range block.Succs {
			if prev, tracksInput := in[succ]; tracksInput && prev|out != prev {
				in[succ] = prev | out
				work = append(work, succ)
			}
		}
	}
	return result
}

// Analysis keeps the latest results for callers to consult in callee-first order.
type Analysis struct {
	Graph     *callgraph.Graph
	functions map[llvm.Value]Function
}

// Analyze evaluates the caller with this invocation's predicate and the
// previously analyzed callees.
//
//	A -> B -> park
//	Once B has been analyzed, call @B is an init site in A.
func (a *Analysis) Analyze(caller *callgraph.Node, fn llvm.Value, needInits func(llvm.Value) bool) Function {
	if a.functions == nil {
		a.functions = make(map[llvm.Value]Function)
	}

	// L: select(plain, f) -> call %target -> K. An unresolved arm makes L
	// AfterInit even if the other arm is known to complete synchronously.
	indirect := make(map[llvm.Value]bool)
	if body := a.Graph.Nodes[fn]; body != nil {
		for _, edge := range body.Out {
			indirect[edge.Site] = indirect[edge.Site] || a.functions[edge.Callee.Func].reachesInit()
		}
		for _, edge := range body.Unresolved {
			indirect[edge.Site] = true
		}
	}

	// D$coro: call @B -> call %f. Resolve B by its symbol; an indirect
	// call absent from the input graph is unknown. Record D$coro's own sites.
	sites := make(map[llvm.Value]bool)
	for _, bb := range fn.BasicBlocks() {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			switch inst.InstructionOpcode() {
			case llvm.Call, llvm.Invoke, llvm.CallBr:
				callee := inst.CalledValue()
				if !callee.IsAInlineAsm().IsNil() {
					continue
				}
				if direct := a.Graph.Nodes[callee]; direct != nil {
					if a.functions[direct.Func].reachesInit() {
						sites[inst] = true
					}
				} else if callee.IsAFunction().IsNil() {
					if maySuspend, resolved := indirect[inst]; !resolved || maySuspend {
						sites[inst] = true
					}
				}
			}
		}
	}

	f := Analyze(fn, func(inst llvm.Value) bool {
		return sites[inst] || (needInits != nil && needInits(inst))
	})
	f.Calls = sites
	a.functions[caller.Func] = f
	return f
}

func (f Function) reachesInit() bool {
	for _, block := range f.Blocks {
		if block.Color&AfterInit != 0 {
			return true
		}
	}
	return false
}

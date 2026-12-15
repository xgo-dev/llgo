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

	// HasInit records whether an instruction in this block matched needInits.
	//
	//	entry -> A(park) -> B(ret)
	//	A.HasInit = true, B.HasInit = false, both exit AfterInit.
	HasInit bool
}

// Function retains the block order of its LLVM definition.
type Function struct {
	Value  llvm.Value
	Blocks []*Block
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

	// entry -> K <- orphan: all three blocks keep their LLVM positions.
	// Only entry reaches K in the worklist, so K.Preds = [entry].
	basicBlocks := fn.BasicBlocks()
	result.Blocks = make([]*Block, len(basicBlocks))
	blocks := make(map[llvm.BasicBlock]*Block, len(basicBlocks))
	for i, bb := range basicBlocks {
		block := &Block{Value: bb.AsValue()}
		result.Blocks[i] = block
		blocks[bb] = block
	}

	entry := result.Blocks[0]
	in := make(map[*Block]Color, len(basicBlocks))
	in[entry] = BeforeInit
	work := []*Block{entry}
	for len(work) > 0 {
		block := work[len(work)-1]
		work = work[:len(work)-1]
		if block.Color == Unreachable {
			bb := block.Value.AsBasicBlock()
			if needInits != nil {
				for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
					if needInits(inst) {
						block.HasInit = true
						break
					}
				}
			}
			term := bb.LastInstruction()
			for i := range term.SuccessorsCount() {
				succ := blocks[term.Successor(i)]
				block.Succs = append(block.Succs, succ)
				succ.Preds = append(succ.Preds, block)
			}
		}

		// entry -> H -> A(park) -> H: IN[H] grows from 01 to 11.
		// OUT[A] stays 10 because A contains an init site.
		out := in[block]
		if block.HasInit {
			out = AfterInit
		}
		if out == block.Color {
			continue
		}
		block.Color = out
		for _, succ := range block.Succs {
			prev := in[succ]
			if prev|out != prev {
				in[succ] = prev | out
				work = append(work, succ)
			}
		}
	}
	return result
}

// Analysis keeps the latest results for callers to consult in callee-first order.
type Analysis struct {
	functions map[llvm.Value]Function
}

// Analyze evaluates the caller with this invocation's predicate and the
// previously analyzed callees.
//
//	A -> B -> park
//	Once B has been analyzed, call @B is an init site in A.
func (a *Analysis) Analyze(caller *callgraph.Node, needInits func(llvm.Value) bool) Function {
	if a.functions == nil {
		a.functions = make(map[llvm.Value]Function)
	}

	sites := make(map[llvm.Value]bool)
	for _, edge := range caller.Out {
		if a.functions[edge.Callee.Func].reachesInit() {
			sites[edge.Site] = true
		}
	}
	f := Analyze(caller.Func, func(inst llvm.Value) bool {
		return sites[inst] || (needInits != nil && needInits(inst))
	})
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

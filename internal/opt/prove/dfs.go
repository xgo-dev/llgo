package prove

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type domDFSFrame struct {
	bid       ssa.BlockID
	mark      scopeMark
	slcMark   int
	plsMark   int
	childMark scopeMark
	hasChild  bool
	children  []ssa.BlockID
	nextChild int
}

// walkDomTreeIterative performs the exact preorder/postorder dominator-tree
// traversal for proveFunc using an explicit heap slice instead of call-stack
// recursion. This guarantees O(1) OS stack usage even for deep linear CFGs
// (such as long short-circuit chains) under -O0 self-host compilation on
// fixed-size worker stacks.
func walkDomTreeIterative(
	fn goir.Func,
	dt *ssa.DomTree,
	ft *factsTable,
	slc *sliceLoadScope,
	pls *pureLoadScope,
	visitBlock func(bid ssa.BlockID),
) {
	enter := func(bid ssa.BlockID) domDFSFrame {
		f := domDFSFrame{
			bid:      bid,
			mark:     ft.push(),
			slcMark:  slc.push(),
			plsMark:  pls.push(),
			children: dt.Children(bid),
		}
		visitBlock(bid)
		return f
	}
	stack := make([]domDFSFrame, 1, 32)
	stack[0] = enter(fn.EntryBlock())
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.hasChild {
			ft.pop(top.childMark)
			top.hasChild = false
		}
		if top.nextChild >= len(top.children) {
			pls.pop(top.plsMark)
			slc.pop(top.slcMark)
			ft.pop(top.mark)
			stack = stack[:len(stack)-1]
			continue
		}
		child := top.children[top.nextChild]
		top.nextChild++
		top.childMark = ft.push()
		top.hasChild = true
		b := fn.Block(top.bid)
		if b.Kind() == goir.BlockIf && b.Succ(0) != b.Succ(1) && hasUniqueEntryPredFrom(fn, dt, child, top.bid) {
			if b.Succ(0) == child {
				ft.applyCond(b.Control(0), true)
			} else if b.Succ(1) == child {
				ft.applyCond(b.Control(0), false)
			}
		}
		stack = append(stack, enter(child))
	}
}

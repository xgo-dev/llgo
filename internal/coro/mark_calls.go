package coro

import (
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

// IsNormal reports whether the function is reached only by ordinary calls.
func (c Call) IsNormal() bool { return c == normalCall }

// IsDual reports whether both environments reach the function, as in f(); go f().
func (c Call) IsDual() bool { return c == bothCalls }

type markCallPass struct {
	passContext
}

func newMarkCallPass(ctx passContext) pass {
	return markCallPass{ctx}
}

func (p markCallPass) runPass() {
	calls := p.calls
	var work []*callgraph.Node
	reach := func(n *callgraph.Node, env Call) {
		if env&^calls[n] != noCalls {
			calls[n] |= env
			work = append(work, n)
		}
	}

	for n := range p.colors {
		switch n.Func.Name() {
		case "main.main", "main.init":
			reach(n, normalCall)
		}
	}
	for _, root := range p.roots {
		reach(root, coroutineCall)
	}
	for len(work) != 0 {
		caller := work[len(work)-1]
		work = work[:len(work)-1]
		for _, edge := range caller.Out {
			// A go statement starts its entry in a new G. NewProc itself
			// does not inherit the entry's coroutine calls.
			if edge.Callee.Func.Name() != newProc {
				reach(edge.Callee, calls[caller])
			}
		}
	}

	type markers struct {
		kind         int
		single, dual llvm.Metadata
	}
	byContext := make(map[llvm.Context]markers)
	for caller, env := range calls {
		if env&coroutineCall == 0 {
			continue
		}
		for _, edge := range caller.Out {
			if edge.Callee.Func.Name() == newProc || p.colors[edge.Callee]&coloring.Colored == 0 {
				continue
			}
			// For f(); go f(), only the coroutine-side call needs the dual
			// hint. Both sites keep their real target for IPSCCP.
			ctx := edge.Site.Type().Context()
			pair, ok := byContext[ctx]
			if !ok {
				pair = markers{
					kind:   ctx.MDKindID("llgo.coro.call"),
					single: ctx.MDNode(nil),
					dual:   ctx.MDNode([]llvm.Metadata{ctx.MDString("dual")}),
				}
				byContext[ctx] = pair
			}
			marker := pair.single
			if calls[edge.Callee].IsDual() {
				marker = pair.dual
			}
			edge.Site.SetMetadata(pair.kind, marker)
		}
	}
}

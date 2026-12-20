package coro

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llvm"
)

const runtimePrefix = env.LLGoRuntimePkg + "/internal/runtime."
const newProc = runtimePrefix + "NewProc"

// LLGo hides closure code pointers with ptr asm "", "=r,0"(ptr %fn).
// The native call must keep its hidden environment ABI; only the analysis
// follows %fn through that exact register tie.
func closureCodeInput(v llvm.Value) llvm.Value {
	if v.IsACallInst().IsNil() || v.CalledValue().IsAInlineAsm().IsNil() ||
		v.ArgOperandsCount() != 1 || v.Type().TypeKind() != llvm.PointerTypeKind || v.Type() != v.Operand(0).Type() {
		return llvm.Value{}
	}
	asm := v.CalledValue().InlineAsmInfo()
	if asm.Assembly != "" || asm.Constraints != "=r,0" || asm.HasSideEffects || asm.IsAlignStack || asm.CanThrow ||
		asm.Dialect != llvm.InlineAsmDialectATT || asm.Type.IsFunctionVarArg() || asm.Type.ParamTypesCount() != 1 {
		return llvm.Value{}
	}
	return v.Operand(0)
}

func goroutineRoots(g *callgraph.Graph) []*callgraph.Node {
	var spawn, alloc *callgraph.Node
	var roots []*callgraph.Node
	for fn, node := range g.Nodes {
		if fn == node.Func {
			switch fn.Name() {
			case runtimePrefix + "mainStart":
				// runtime.main → mainStart → main.init → main.main
				// The first G has no source-level go statement.
				if !fn.IsDeclaration() {
					roots = append(roots, node)
				}
			case newProc:
				spawn = node
			case runtimePrefix + "AllocRoot":
				alloc = node
			}
		}
	}
	if spawn == nil || len(spawn.In) == 0 {
		return roots
	}
	for fn, node := range g.Nodes {
		if node.Func != fn {
			continue
		}
		node.Unresolved = slices.DeleteFunc(node.Unresolved, func(edge *callgraph.Edge) bool {
			return !closureCodeInput(edge.Site).IsNil()
		})
	}
	starts := make(map[llvm.Value]*callgraph.Node)
	for _, edge := range spawn.In {
		site := edge.Site
		if site.ArgOperandsCount() != 2 {
			continue
		}
		entry := g.Nodes[site.Operand(0)]
		if entry == nil || entry.Func.IsDeclaration() || entry.Func.ParamsCount() != 1 {
			continue
		}
		roots = append(roots, entry)
		// Go emits one entry per go statement. If another site also uses the
		// entry, one startup record cannot prove its indirect call target.
		entryFn := site.Operand(0)
		if entryFn.IsDeclaration() || !entryFn.FirstUse().NextUse().IsNil() {
			continue
		}
		starts[site] = entry
	}
	if len(starts) != 0 {
		connectStartupCalls(g, alloc, starts)
	}
	return roots
}

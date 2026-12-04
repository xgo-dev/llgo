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
	var spawn *callgraph.Node
	for fn, node := range g.Nodes {
		if fn.Name() == newProc && node.Func == fn {
			spawn = node
			break
		}
	}
	if spawn == nil || len(spawn.In) == 0 {
		return nil
	}
	for fn, node := range g.Nodes {
		if node.Func != fn {
			continue
		}
		node.Unresolved = slices.DeleteFunc(node.Unresolved, func(edge *callgraph.Edge) bool {
			return !closureCodeInput(edge.Site).IsNil()
		})
	}
	var roots []*callgraph.Node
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
		for _, edge := range slices.Clone(entry.Unresolved) {
			call := edge.Site
			if call.InstructionParent().Parent() != entryFn {
				continue
			}
			target := startupTarget(call.CalledValue(), entryFn.Param(0), site)
			if callee := g.Nodes[target]; callee != nil {
				g.AddEdge(entry, call, callee)
			}
		}
	}
	return roots
}

// A named function occupies record[0]; a closure's code occupies
// record[0][0]. Follow only the requested fields through SSA definitions.
func startupTarget(code, param, spawn llvm.Value) (target llvm.Value) {
	type field struct {
		value llvm.Value
		depth int
	}
	work := []field{{code, 0}}
	seen := make(map[field]bool)
	for len(work) != 0 {
		f := work[len(work)-1]
		work = work[:len(work)-1]
		if seen[f] {
			continue
		}
		seen[f] = true
		v := f.value
		switch {
		case !v.IsAFunction().IsNil() && f.depth == 0:
			if !target.IsNil() && target != v {
				return llvm.Value{}
			}
			target = v
		case !v.IsAPHINode().IsNil():
			for i := 0; i < v.IncomingCount(); i++ {
				work = append(work, field{v.IncomingValue(i), f.depth})
			}
		case !v.IsASelectInst().IsNil():
			work = append(work, field{v.Operand(1), f.depth}, field{v.Operand(2), f.depth})
		case !v.IsAExtractValueInst().IsNil():
			indices := v.Indices()
			if f.depth+len(indices) > 2 || slices.ContainsFunc(indices, func(i uint32) bool { return i != 0 }) {
				return llvm.Value{}
			}
			work = append(work, field{v.Operand(0), f.depth + len(indices)})
		case !v.IsALoadInst().IsNil() && v.Operand(0) == param && f.depth > 0:
			saved := startupField(spawn, v.Type())
			if saved.IsNil() {
				return llvm.Value{}
			}
			work = append(work, field{saved, f.depth - 1})
		case !v.IsAInsertValueInst().IsNil() && f.depth == 1 && len(v.Indices()) == 1:
			if v.Indices()[0] == 0 {
				work = append(work, field{v.Operand(1), 0})
			} else {
				work = append(work, field{v.Operand(0), 1})
			}
		case !v.IsAConstantStruct().IsNil() && f.depth > 0 && v.OperandsCount() > 0:
			work = append(work, field{v.Operand(0), f.depth - 1})
		default:
			raw := closureCodeInput(v)
			if raw.IsNil() {
				return llvm.Value{}
			}
			work = append(work, field{raw, f.depth})
		}
	}
	return target
}

// The frontend initializes a fresh AllocRoot record before passing it to
// NewProc. Only use its first field when all uses are field stores or that
// handoff; a second write or an escaped slot cannot identify a unique target.
func startupField(spawn llvm.Value, layout llvm.Type) llvm.Value {
	record := spawn.Operand(1)
	if record.IsACallInst().IsNil() || record.CalledValue().Name() != runtimePrefix+"AllocRoot" ||
		record.InstructionParent() != spawn.InstructionParent() || layout.TypeKind() != llvm.StructTypeKind {
		return llvm.Value{}
	}
	var store llvm.Value
	for use := record.FirstUse(); !use.IsNil(); use = use.NextUse() {
		slot := use.User()
		if slot == spawn {
			continue
		}
		if slot.IsAGetElementPtrInst().IsNil() || slot.Operand(0) != record || slot.GEPSourceElementType() != layout ||
			slot.OperandsCount() != 3 || slot.Operand(1).IsAConstantInt().IsNil() || slot.Operand(1).ZExtValue() != 0 ||
			slot.Operand(2).IsAConstantInt().IsNil() {
			return llvm.Value{}
		}
		first := slot.Operand(2).ZExtValue() == 0
		for u := slot.FirstUse(); !u.IsNil(); u = u.NextUse() {
			write := u.User()
			if write.IsAStoreInst().IsNil() || write.Operand(1) != slot || write.Operand(0) == slot {
				return llvm.Value{}
			}
			if first {
				if !store.IsNil() || write.Operand(0).Type() != layout.StructElementTypes()[0] {
					return llvm.Value{}
				}
				store = write
			}
		}
	}
	for i := llvm.PrevInstruction(spawn); !i.IsNil() && i != record; i = llvm.PrevInstruction(i) {
		if i == store {
			return store.Operand(0)
		}
	}
	return llvm.Value{}
}

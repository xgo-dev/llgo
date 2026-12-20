package coro

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llvm"
)

// Follow the code pointer in a NewProc record, e.g. {sleeper, gp}, from its
// initialization into the wrapper's load. Both end up using the same first word.
func connectStartupCalls(g *callgraph.Graph, alloc *callgraph.Node, starts map[llvm.Value]*callgraph.Node) {
	uses := make(map[llvm.Value][]llvm.Value)
	derived := make(map[llvm.Value]bool)
	add := func(from, to llvm.Value) {
		uses[from] = append(uses[from], to)
		derived[to] = true
	}
	bodies := make(map[llvm.Value]bool)
	sites := make(map[llvm.Value]*callgraph.Node)
	for spawn, node := range starts {
		entry := spawn.Operand(0)
		bodies[entry] = true
		for _, edge := range node.Unresolved {
			site := edge.Site
			if site.InstructionParent().Parent() == entry {
				sites[site] = nil
			}
		}
	}
	if alloc != nil {
		for _, edge := range alloc.In {
			record := edge.Site
			for u := record.FirstUse(); !u.IsNil(); u = u.NextUse() {
				spawn := u.User()
				if starts[spawn] == nil || spawn.Operand(1) != record || spawn.InstructionParent() != record.InstructionParent() {
					continue
				}
				entry := spawn.Operand(0)
				layout := llvm.NewTargetData(entry.GlobalParent().DataLayout())
				stored, loads := startupHandoff(layout, record, spawn, entry.Param(0))
				layout.Dispose()
				for _, load := range loads {
					add(stored, load)
				}
				if len(loads) != 0 {
					bodies[edge.Site.InstructionParent().Parent()] = true
				}
			}
		}
	}

	// A closure carries its code in field zero. For example, inserting the
	// environment into field one preserves the code from the original aggregate.
	for fn := range bodies {
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				switch inst.InstructionOpcode() {
				case llvm.PHI:
					for i := 0; i < inst.IncomingCount(); i++ {
						add(inst.IncomingValue(i), inst)
					}
				case llvm.Select:
					add(inst.Operand(1), inst)
					add(inst.Operand(2), inst)
				case llvm.ExtractValue, llvm.InsertValue:
					first := !slices.ContainsFunc(inst.Indices(), func(i uint32) bool { return i != 0 })
					if inst.InstructionOpcode() == llvm.InsertValue && first {
						add(inst.Operand(1), inst)
					} else if first || inst.InstructionOpcode() == llvm.InsertValue {
						add(inst.Operand(0), inst)
					}
				case llvm.Call:
					if input := closureCodeInput(inst); !input.IsNil() {
						add(input, inst)
					}
				}
			}
		}
	}

	values := make(map[llvm.Value]*callgraph.Node)
	var work []llvm.Value
	merge := func(value llvm.Value, target *callgraph.Node) {
		if old, seen := values[value]; seen {
			if old == nil || old == target {
				return
			}
			target = nil
		}
		values[value] = target
		work = append(work, value)
	}
	for source := range uses {
		if !derived[source] {
			literal := source
			for !literal.IsAConstantStruct().IsNil() && literal.OperandsCount() != 0 {
				literal = literal.Operand(0)
			}
			merge(source, g.Nodes[literal])
		}
	}
	for len(work) != 0 {
		value := work[len(work)-1]
		work = work[:len(work)-1]
		target := values[value]
		for _, copy := range uses[value] {
			merge(copy, target)
		}
		if derived[value] {
			for u := value.FirstUse(); !u.IsNil(); u = u.NextUse() {
				site := u.User()
				if _, pending := sites[site]; pending && site.CalledValue() == value {
					sites[site] = target
				}
			}
		}
	}
	for site, target := range sites {
		if target != nil {
			g.AddEdge(g.Nodes[site.InstructionParent().Parent()], site, target)
		}
	}
}

// A fresh record has one initialization of its code word before NewProc.
// Other fields may be written, as in a pointer-width GEP for the first argument.
func startupHandoff(layout llvm.TargetData, record, spawn, param llvm.Value) (llvm.Value, []llvm.Value) {
	var write llvm.Value
	minOffset := ^uint64(0)
	ok := startupAccesses(layout, record, spawn, func(inst, address llvm.Value, offset uint64) bool {
		if inst.IsAStoreInst().IsNil() || inst.Operand(1) != address || inst.Operand(0) == address {
			return false
		}
		if offset != 0 {
			minOffset = min(minOffset, offset)
			return true
		}
		if !write.IsNil() {
			return false
		}
		write = inst
		return true
	})
	if !ok || write.IsNil() || write.InstructionParent() != spawn.InstructionParent() {
		return llvm.Value{}, nil
	}
	for i := llvm.NextInstruction(record); i != spawn; i = llvm.NextInstruction(i) {
		if i != write {
			continue
		}
		value := write.Operand(0)
		word := startupWordType(value.Type())
		if word.IsNil() || minOffset < layout.TypeStoreSize(word) {
			break
		}
		var loads []llvm.Value
		ok := startupAccesses(layout, param, llvm.Value{}, func(inst, address llvm.Value, offset uint64) bool {
			if inst.IsALoadInst().IsNil() || inst.Operand(0) != address {
				return false
			}
			if offset == 0 && !inst.IsVolatile() && startupWordType(inst.Type()) == word {
				loads = append(loads, inst)
			}
			return true
		})
		if ok {
			return value, loads
		}
		break
	}
	return llvm.Value{}, nil
}

func startupWordType(t llvm.Type) llvm.Type {
	for t.TypeKind() == llvm.StructTypeKind && t.StructElementTypesCount() != 0 {
		t = t.StructElementTypes()[0]
	}
	if t.TypeKind() == llvm.PointerTypeKind {
		return t
	}
	return llvm.Type{}
}

// The frontend uses a field GEP at -O0. Optimization can use the base address
// for field zero and a constant byte offset for another field.
func startupAccesses(layout llvm.TargetData, base, handoff llvm.Value, visit func(inst, address llvm.Value, offset uint64) bool) bool {
	for u := base.FirstUse(); !u.IsNil(); u = u.NextUse() {
		user := u.User()
		if user == handoff {
			continue
		}
		if user.IsAGetElementPtrInst().IsNil() {
			if !visit(user, base, 0) {
				return false
			}
			continue
		}
		if user.Operand(0) != base {
			return false
		}
		t := user.GEPSourceElementType()
		var offset uint64
		switch {
		case t.TypeKind() == llvm.StructTypeKind && user.OperandsCount() == 3:
			outer, field := user.Operand(1), user.Operand(2)
			if outer.IsAConstantInt().IsNil() || outer.Type().IntTypeWidth() > 64 || outer.ZExtValue() != 0 ||
				field.IsAConstantInt().IsNil() || field.ZExtValue() >= uint64(t.StructElementTypesCount()) {
				return false
			}
			offset = layout.ElementOffset(t, int(field.ZExtValue()))
		case t == base.Type().Context().Int8Type() && user.OperandsCount() == 2:
			index := user.Operand(1)
			if index.IsAConstantInt().IsNil() || index.Type().IntTypeWidth() > 64 || index.SExtValue() < 0 {
				return false
			}
			offset = index.ZExtValue()
		default:
			return false
		}
		for use := user.FirstUse(); !use.IsNil(); use = use.NextUse() {
			if !visit(use.User(), user, offset) {
				return false
			}
		}
	}
	return true
}

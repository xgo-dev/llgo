package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llvm"
)

// static itab.fun[i] ──────┐
// type.methods[i].Ifn_ ────┴→ Read → wait
// Both tables supply the same interface entry, even for a value receiver.
type interfaceTable struct {
	global llvm.Value
	static bool
}

func collectInterfaceTables(mods []llvm.Module, graph *callgraph.Graph) ([]interfaceTable, map[*callgraph.Node]bool) {
	var tables []interfaceTable
	roots := make(map[*callgraph.Node]bool)
	for _, mod := range mods {
		for g := mod.FirstGlobal(); !g.IsNil(); g = llvm.NextGlobal(g) {
			init := g.Initializer()
			if init.IsNil() || init.IsAConstantStruct().IsNil() || init.OperandsCount() == 0 {
				continue
			}
			array := init.Operand(init.OperandsCount() - 1)
			if array.IsAConstantArray().IsNil() {
				continue
			}
			static := strings.HasPrefix(g.Name(), "_llgo_itab$")
			elem := array.Type().ElementType()
			if !static && (elem.TypeKind() != llvm.StructTypeKind || elem.StructName() != env.LLGoRuntimePkg+"/abi.Method") {
				continue
			}
			table := interfaceTable{global: g, static: static}
			tables = append(tables, table)
			for i := range array.OperandsCount() {
				if node := graph.Nodes[table.ifn(array.Operand(i))]; node != nil {
					roots[node] = true
				}
			}
		}
	}
	return tables, roots
}

func (t interfaceTable) ifn(slot llvm.Value) llvm.Value {
	if !t.static {
		slot = slot.Operand(2)
	}
	if !slot.IsAConstantStruct().IsNil() {
		return slot.Operand(0) // Padded pointer storage: { ptr, i32 }.
	}
	return slot
}

// {Ifn: Read, Tfn: Read} -> {Ifn: Read$coro, Tfn: Read}
// Rebuild only the enclosing constants so other uses keep their entry.
func (t interfaceTable) rewrite(graph *callgraph.Graph, symbols map[*callgraph.Node]string) bool {
	init := t.global.Initializer()
	last := init.OperandsCount() - 1
	array := init.Operand(last)
	var slots []llvm.Value
	for i := range array.OperandsCount() {
		slot := array.Operand(i)
		fn := t.ifn(slot)
		name, ok := symbols[graph.Nodes[fn]]
		if !ok {
			continue
		}
		if slots == nil {
			slots = constantFields(array)
		}
		entry := targetEntry(fn, name)
		storage := slot
		if !t.static {
			storage = slot.Operand(2)
		}
		if !storage.IsAConstantStruct().IsNil() {
			entry = llvm.ConstNamedStruct(storage.Type(), []llvm.Value{entry, storage.Operand(1)})
		}
		if !t.static {
			fields := constantFields(slot)
			fields[2] = entry
			entry = llvm.ConstNamedStruct(slot.Type(), fields)
		}
		slots[i] = entry
	}
	if slots == nil {
		return false
	}
	fields := constantFields(init)
	fields[last] = llvm.ConstArray(array.Type().ElementType(), slots)
	t.global.SetInitializer(llvm.ConstNamedStruct(init.Type(), fields))
	return true
}

func constantFields(value llvm.Value) []llvm.Value {
	fields := make([]llvm.Value, value.OperandsCount())
	for i := range fields {
		fields[i] = value.Operand(i)
	}
	return fields
}

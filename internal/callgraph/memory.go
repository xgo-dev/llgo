// Local memory copies use LLVM's object, byte offset and access size model.
package callgraph

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llvm"
)

type memoryRange struct {
	offset, size uint64
}

func (r memoryRange) overlaps(s memoryRange) bool {
	if r.offset < s.offset {
		return s.offset-r.offset < r.size
	}
	return r.offset-s.offset < s.size
}

type memoryAccess struct {
	inst llvm.Value
	site llvm.Value // The call site when a straight-line helper accesses the object.
	span memoryRange
}

type memoryCopies struct {
	origin map[llvm.Value]llvm.Value   // Load to its proven SSA source.
	reads  map[llvm.Value][]llvm.Value // Store to the loads it can supply.
}

func (m memoryCopies) exactStoreCopies(store llvm.Value) ([]llvm.Value, bool) {
	reads, ok := m.reads[store]
	return reads, ok
}

// Fixed-size GEPs include byte-addressed fields emitted by optimization. For
// example an i64 offset of 2^32 on a target with 32-bit GEP indices means zero.
func gepOffset(v llvm.Value, layout llvm.TargetData) (uint64, bool) {
	t := v.GEPSourceElementType()
	if !fixedMemoryType(t) {
		return 0, false
	}
	var offset uint64
	for i := 1; i < v.OperandsCount(); i++ {
		index := v.Operand(i)
		if index.IsAConstantInt().IsNil() || index.Type().IntTypeWidth() > 64 {
			return 0, false
		}
		if i > 1 {
			switch t.TypeKind() {
			case llvm.StructTypeKind:
				field := int(index.ZExtValue())
				offset += layout.ElementOffset(t, field)
				t = t.StructElementTypes()[field]
				continue
			case llvm.ArrayTypeKind, llvm.VectorTypeKind:
				t = t.ElementType()
			default:
				return 0, false
			}
		}
		offset += uint64(index.SExtValue()) * layout.TypeAllocSize(t)
	}
	return offset, true
}

func fixedMemoryType(t llvm.Type) bool {
	switch t.TypeKind() {
	case llvm.StructTypeKind:
		if t.IsStructOpaque() {
			return false
		}
		for _, field := range t.StructElementTypes() {
			if !fixedMemoryType(field) {
				return false
			}
		}
		return true
	case llvm.ArrayTypeKind, llvm.VectorTypeKind:
		return fixedMemoryType(t.ElementType())
	case llvm.IntegerTypeKind, llvm.PointerTypeKind, llvm.HalfTypeKind, llvm.BFloatTypeKind,
		llvm.FloatTypeKind, llvm.DoubleTypeKind, llvm.X86_FP80TypeKind, llvm.FP128TypeKind, llvm.PPC_FP128TypeKind:
		return true
	}
	return false
}

type memoryIndex struct {
	bases    []llvm.Value
	order    map[llvm.Value]int
	incoming map[llvm.Value][]llvm.Value
}

// A parameter or global need not be private for an ordinary load immediately
// after a store to the same field. Other bases may alias it, and calls may write it.
func (idx *memoryIndex) scanBlock(bb llvm.BasicBlock, layout llvm.TargetData) {
	var base llvm.Value
	last := make(map[pointerField]llvm.Value)
	for i := bb.FirstInstruction(); !i.IsNil(); i = llvm.NextInstruction(i) {
		var ptr llvm.Value
		var t llvm.Type
		op := i.InstructionOpcode()
		switch op {
		case llvm.Alloca:
			idx.bases = append(idx.bases, i)
		case llvm.Call, llvm.Invoke:
			if i.Type().TypeKind() == llvm.PointerTypeKind && isNoAliasCall(i) {
				idx.bases = append(idx.bases, i)
			}
			idx.order[i] = len(idx.order)
		case llvm.Load, llvm.Store:
			idx.order[i] = len(idx.order)
		}
		switch op {
		case llvm.Store:
			ptr, t = i.Operand(1), i.Operand(0).Type()
		case llvm.Load:
			if len(last) == 0 {
				continue
			}
			ptr, t = i.Operand(0), i.Type()
		case llvm.GetElementPtr, llvm.Alloca, llvm.Select, llvm.PHI, llvm.BitCast,
			llvm.ExtractValue, llvm.InsertValue, llvm.ICmp, llvm.Add, llvm.Sub:
			continue
		default:
			clear(last)
			continue
		}
		if i.IsVolatile() || i.Ordering() != llvm.AtomicOrderingNotAtomic || !fixedMemoryType(t) {
			clear(last)
			continue
		}
		width := layout.IndexTypeSizeInBits(ptr.Type())
		if width == 0 || width > 64 {
			clear(last)
			continue
		}
		mask := ^uint64(0) >> (64 - width)
		var offset uint64
		for !ptr.IsAGetElementPtrInst().IsNil() || (!ptr.IsAConstantExpr().IsNil() && ptr.Opcode() == llvm.GetElementPtr) {
			delta, ok := gepOffset(ptr, layout)
			if !ok {
				break
			}
			offset = (offset + delta) & mask
			ptr = ptr.Operand(0)
		}
		size := layout.TypeStoreSize(t)
		if size == 0 {
			continue
		}
		if size-1 > mask-offset {
			clear(last)
			continue
		}
		field := pointerField{memoryRange{offset, size}, t}
		if op == llvm.Load {
			if ptr == base && !last[field].IsNil() {
				idx.incoming[i] = []llvm.Value{last[field]}
			}
			continue
		}
		if ptr != base {
			clear(last)
			base = ptr
		} else {
			for f := range last {
				if f.span.overlaps(field.span) {
					delete(last, f)
				}
			}
		}
		if t.TypeKind() == llvm.PointerTypeKind {
			last[field] = i
		}
	}
}

// Collect accesses by following the allocation's address uses. An opaque use
// such as clobber(&s) can overwrite any field and makes the object ineligible.
func objectAccesses(base llvm.Value, layout llvm.TargetData, order map[llvm.Value]int) ([]memoryAccess, bool) {
	width := layout.IndexTypeSizeInBits(base.Type())
	if width == 0 || width > 64 {
		return nil, false
	}
	mask := ^uint64(0) >> (64 - width)
	type address struct {
		v      llvm.Value
		offset uint64
	}
	work := []address{{v: base}}
	accesses := make(map[llvm.Value][]memoryAccess)
	helpers := make(map[llvm.Value]llvm.Value)
	owner := base.InstructionParent().Parent()
	for len(work) != 0 {
		p := work[len(work)-1]
		work = work[:len(work)-1]
		for u := p.v.FirstUse(); !u.IsNil(); u = u.NextUse() {
			inst := u.User()
			if inst.IsAInstruction().IsNil() {
				return nil, false
			}
			fn := inst.InstructionParent().Parent()
			var t llvm.Type
			switch inst.InstructionOpcode() {
			case llvm.GetElementPtr:
				delta, ok := gepOffset(inst, layout)
				if !ok || u != inst.OperandUse(0) || inst.Type().TypeKind() != llvm.PointerTypeKind {
					return nil, false
				}
				work = append(work, address{inst, (p.offset + delta) & mask})
				continue
			case llvm.Call:
				callee := inst.CalledValue().IsAFunction()
				if callee.IsNil() || callee == owner || callee.IsDeclaration() ||
					(callee.Linkage() != llvm.InternalLinkage && callee.Linkage() != llvm.PrivateLinkage) ||
					callee.BasicBlocksCount() != 1 || !callee.FirstUse().NextUse().IsNil() ||
					callee.EntryBasicBlock().LastInstruction().InstructionOpcode() != llvm.Ret {
					return nil, false
				}
				// With one direct caller, set(&s) and its formal address name the
				// same object. A byval formal would instead address its own copy.
				var param llvm.Value
				for i := range min(inst.ArgOperandsCount(), callee.ParamsCount()) {
					if inst.OperandUse(i) == u && callee.Param(i).Type() == p.v.Type() &&
						inst.GetCallSiteEnumAttribute(i+1, llvm.AttributeKindID("byval")).IsNil() &&
						callee.GetEnumAttributeAtIndex(i+1, llvm.AttributeKindID("byval")).IsNil() {
						param = callee.Param(i)
						break
					}
				}
				if param.IsNil() {
					return nil, false
				}
				if _, seen := helpers[inst]; !seen {
					helpers[inst] = callee
					accesses[fn] = append(accesses[fn], memoryAccess{inst: inst})
				}
				work = append(work, address{param, p.offset})
				continue
			case llvm.Load:
				t = inst.Type()
			case llvm.Store:
				if u != inst.OperandUse(1) {
					return nil, false
				}
				t = inst.Operand(0).Type()
			default:
				return nil, false
			}
			if !fixedMemoryType(t) {
				return nil, false
			}
			size := layout.TypeStoreSize(t)
			if size == 0 {
				continue
			}
			if size-1 > mask-p.offset {
				return nil, false
			}
			accesses[fn] = append(accesses[fn], memoryAccess{inst: inst, span: memoryRange{p.offset, size}})
		}
	}
	for _, list := range accesses {
		slices.SortFunc(list, func(a, b memoryAccess) int { return cmp.Compare(order[a.inst], order[b.inst]) })
	}
	if len(helpers) == 0 {
		return accesses[owner], true
	}
	var ordered []memoryAccess
	var expand func(fn, site llvm.Value)
	expand = func(fn, site llvm.Value) {
		for _, a := range accesses[fn] {
			if callee, ok := helpers[a.inst]; ok {
				point := site
				if point.IsNil() {
					point = a.inst
				}
				expand(callee, point)
			} else {
				a.site = site
				ordered = append(ordered, a)
			}
		}
	}
	expand(owner, llvm.Value{})
	return ordered, true
}

type pointerField struct {
	span memoryRange
	typ  llvm.Type
}

// At a load we need every reaching write, including a path with no write.
// Following (block, last store) pairs handles backedges without numbering paths.
func reachingStores(base llvm.Value, accesses []memoryAccess, incoming map[llvm.Value][]llvm.Value) {
	fields := make(map[pointerField]bool)
	for _, a := range accesses {
		if a.inst.InstructionOpcode() == llvm.Load && a.inst.Type().TypeKind() == llvm.PointerTypeKind &&
			!a.inst.IsVolatile() && a.inst.Ordering() == llvm.AtomicOrderingNotAtomic {
			fields[pointerField{a.span, a.inst.Type()}] = true
		}
	}
	for field := range fields {
		blocks := make(map[llvm.BasicBlock][]llvm.Value)
		writes := make(map[llvm.Value]llvm.Value)
		hasStore := false
		// A dynamic execution of the allocation begins with unknown contents.
		blocks[base.InstructionParent()] = []llvm.Value{base}
		writes[base] = llvm.Value{}
		for _, a := range accesses {
			i := a.inst
			if !field.span.overlaps(a.span) {
				continue
			}
			if i.InstructionOpcode() == llvm.Store {
				source := llvm.Value{}
				if a.span == field.span && i.Operand(0).Type() == field.typ &&
					!i.IsVolatile() && i.Ordering() == llvm.AtomicOrderingNotAtomic {
					source = i
					hasStore = true
				}
				writes[i] = source
			} else if a.span != field.span || i.Type() != field.typ || i.IsVolatile() || i.Ordering() != llvm.AtomicOrderingNotAtomic {
				continue
			}
			point := i
			if !a.site.IsNil() {
				point = a.site
			}
			b := point.InstructionParent()
			blocks[b] = append(blocks[b], i)
		}
		if !hasStore {
			continue
		}
		type state struct {
			block llvm.BasicBlock
			store llvm.Value
		}
		work := []state{{block: base.InstructionParent()}}
		seen := make(map[state]bool)
		for len(work) != 0 {
			s := work[len(work)-1]
			work = work[:len(work)-1]
			if seen[s] {
				continue
			}
			seen[s] = true
			for _, i := range blocks[s.block] {
				if store, write := writes[i]; write {
					s.store = store
				} else if !slices.Contains(incoming[i], s.store) {
					incoming[i] = append(incoming[i], s.store)
				}
			}
			if len(blocks) == 1 {
				continue // All accesses follow the allocation in its own block.
			}
			term := s.block.LastInstruction()
			for i := range term.SuccessorsCount() {
				work = append(work, state{term.Successor(i), s.store})
			}
		}
	}
}

func findMemoryCopies(functions []llvm.Value, branches map[llvm.Use]Branch) memoryCopies {
	idx := memoryIndex{order: make(map[llvm.Value]int), incoming: make(map[llvm.Value][]llvm.Value)}
	layouts := make(map[llvm.Module]llvm.TargetData)
	for _, fn := range functions {
		if fn.IsDeclaration() {
			continue
		}
		mod := fn.GlobalParent()
		layout, ok := layouts[mod]
		if !ok {
			layout = llvm.NewTargetData(mod.DataLayout())
			layouts[mod] = layout
		}
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			idx.scanBlock(bb, layout)
		}
	}
	for _, base := range idx.bases {
		layout := layouts[base.InstructionParent().Parent().GlobalParent()]
		if accesses, ok := objectAccesses(base, layout, idx.order); ok {
			reachingStores(base, accesses, idx.incoming)
		}
	}
	for _, layout := range layouts {
		layout.Dispose()
	}

	incoming := idx.incoming
	choices := make(map[llvm.Value][]llvm.Value, len(incoming))
	for load, stores := range incoming {
		for _, store := range stores {
			var source llvm.Value
			if !store.IsNil() {
				source = store.Operand(0)
			}
			choices[load] = append(choices[load], source)
		}
	}
	origins := commonSources(choices)
	// Two different stores can still carry the same pointer around a loop:
	// next = select(cond, @f, load(slot)); store next, slot.
	var folded map[llvm.Value]llvm.Value
	for load := range incoming {
		if !origins[load].IsNil() {
			continue
		}
		if folded == nil {
			for u, branch := range branches {
				choices[branch.Merge] = append(choices[branch.Merge], u.UsedValue())
			}
			folded = commonSources(choices)
		}
		origins[load] = folded[load]
	}
	copies := memoryCopies{origin: make(map[llvm.Value]llvm.Value), reads: make(map[llvm.Value][]llvm.Value)}
	for load, stores := range incoming {
		if origins[load].IsNil() {
			continue
		}
		copies.origin[load] = origins[load]
		for _, store := range stores {
			copies.reads[store] = append(copies.reads[store], load)
		}
	}
	return copies
}

// Keep a single SSA identity when all incoming values agree. A zero identity
// represents a conflict or missing write, and never becomes known again.
func commonSources(choices map[llvm.Value][]llvm.Value) map[llvm.Value]llvm.Value {
	users := make(map[llvm.Value][]llvm.Value)
	for dest, sources := range choices {
		for _, source := range sources {
			users[source] = append(users[source], dest)
		}
	}
	result := make(map[llvm.Value]llvm.Value)
	var work []llvm.Value
	for source := range users {
		if _, derived := choices[source]; !derived {
			result[source] = source
			work = append(work, source)
		}
	}
	drain := func() {
		for len(work) != 0 {
			v := work[len(work)-1]
			work = work[:len(work)-1]
			for _, dest := range users[v] {
				candidate := result[v]
				if old, seen := result[dest]; seen {
					if old.IsNil() || old == candidate {
						continue
					}
					candidate = llvm.Value{}
				}
				result[dest] = candidate
				work = append(work, dest)
			}
		}
	}
	drain()
	for dest := range choices {
		if _, seen := result[dest]; !seen {
			result[dest] = llvm.Value{}
			work = append(work, dest)
		}
	}
	drain()
	return result
}

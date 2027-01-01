package inline

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isUnexportedRuntimeNamed(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	name := t.Name()
	if !strings.HasPrefix(name, "runtime.") {
		return false
	}
	rest := name[len("runtime."):]
	return len(rest) > 0 && rest[0] >= 'a' && rest[0] <= 'z'
}

func isUnexportedRuntimeComposite(t goir.Type) bool {
	if !t.Valid() || !t.IsComplete() {
		return false
	}
	if t.Kind() == goir.TypeStruct && isUnexportedRuntimeNamed(t) {
		return true
	}
	if t.Kind() == goir.TypeArray && t.Name() == "" {
		return isUnexportedRuntimeComposite(t.Elem())
	}
	return false
}

// isErasedRuntimePtr reports whether t is a pointer to an unexported runtime
// struct or array that erases to unsafe.Pointer when inlined outside runtime.
func isErasedRuntimePtr(t goir.Type) bool {
	return t.Valid() && t.Name() == "" && t.Kind() == goir.TypePointer && isUnexportedRuntimeComposite(t.Elem())
}

func canMapRuntimeType(typeIdx *goir.TypeMapper, want goir.Type) bool {
	if !want.Valid() {
		return false
	}
	if want.IsMemory() {
		return true
	}
	if isErasedRuntimePtr(want) {
		return true
	}
	if want.Name() == "" && want.Kind() == goir.TypePointer {
		return canMapRuntimeType(typeIdx, want.Elem())
	}
	return typeIdx.CanMap(want)
}

func mapRuntimeType(typeIdx *goir.TypeMapper, want goir.Type, memo map[goir.TypeID]goir.TypeID) (goir.TypeID, error) {
	if !want.Valid() {
		return 0, fmt.Errorf("inline: invalid runtime helper type")
	}
	if want.IsMemory() {
		return typeIdx.MapType(want, true, memo)
	}
	if memo != nil {
		if id, ok := memo[want.ID()]; ok {
			return id, nil
		}
	}
	cache := func(id goir.TypeID) (goir.TypeID, error) {
		if memo != nil {
			memo[want.ID()] = id
		}
		return id, nil
	}
	if isErasedRuntimePtr(want) {
		return cache(typeIdx.FindOrAddBasicType(goir.TypeUnsafePtr))
	}
	if want.Name() == "" && want.Kind() == goir.TypePointer {
		elem := want.Elem()
		if isErasedRuntimePtr(elem) || (elem.Name() == "" && elem.Kind() == goir.TypePointer) {
			elemID, err := mapRuntimeType(typeIdx, elem, memo)
			if err != nil {
				return 0, err
			}
			return cache(typeIdx.FindOrAddPointerType(elemID))
		}
	}
	return typeIdx.MapType(want, true, memo)
}

// canInlineRuntimeHelper checks that every type, global, call target, and
// field/index address inside an audited runtime helper can be cloned cleanly
// into a non-runtime caller without leaking unexported runtime types or
// referencing module-private runtime symbols.
func canInlineRuntimeHelper(typeIdx *goir.TypeMapper, callee goir.Func) bool {
	users := goir.BuildValueUsers(callee)
	erasedLoads := make(map[ssa.ValueID]bool)
	dt := callee.DomTree()
	for _, bid := range dt.RPO() {
		cb := callee.Block(bid)
		for ci := range cb.NumValues() {
			cv := callee.Value(cb.ValueID(ci))
			op := cv.Op()
			if op == goir.OpInitMem || op == goir.OpParam {
				continue
			}
			// Allow loading an unexported runtime struct (e.g. runtime.tlsState)
			// when every user is an OpSelectN field extraction in the same block
			// whose field type maps cleanly (rewritten to offset OpPtrAdd+OpLoad).
			if op == goir.OpLoad && cv.NumArgs() >= 1 &&
				isUnexportedRuntimeComposite(cv.Type()) && cv.Type().Kind() == goir.TypeStruct &&
				isErasedRuntimePtr(cv.Arg(0).Type()) {
				uList := users[cv.ID()]
				if len(uList) == 0 {
					return false
				}
				okUsers := true
				for _, uid := range uList {
					uv := callee.Value(uid)
					if uv.Op() != goir.OpSelectN || uv.BlockID() != bid || uv.NumArgs() != 1 || uv.ArgID(0) != cv.ID() {
						okUsers = false
						break
					}
					fIdx := int(uv.AuxInt())
					if fIdx < 0 || fIdx >= cv.Type().NumFields() || !canMapRuntimeType(typeIdx, uv.Type()) {
						okUsers = false
						break
					}
				}
				if !okUsers {
					return false
				}
				erasedLoads[cv.ID()] = true
				continue
			}
			if goir.IsTupleWithTrailingMem(cv.Type()) {
				nRes := cv.Type().NumTupleElems() - 1
				for ri := range nRes {
					if !canMapRuntimeType(typeIdx, cv.Type().TupleElem(ri)) {
						return false
					}
				}
			} else if !canMapRuntimeType(typeIdx, cv.Type()) {
				return false
			}
			if op.UsesAuxType() && cv.AuxType() != 0 {
				t, ok := cv.AuxTypeHandle()
				if !ok || !canMapRuntimeType(typeIdx, t) {
					return false
				}
			}
			switch op {
			case goir.OpFieldAddr:
				if cv.NumArgs() < 1 {
					return false
				}
				baseT := cv.Arg(0).Type()
				if isErasedRuntimePtr(baseT) {
					elem := baseT.Elem()
					idx := int(cv.AuxInt())
					if elem.Kind() != goir.TypeStruct || idx < 0 || idx >= elem.NumFields() {
						return false
					}
				}
			case goir.OpIndexAddr:
				if cv.NumArgs() < 2 {
					return false
				}
				baseT := cv.Arg(0).Type()
				if isErasedRuntimePtr(baseT) {
					elem := baseT.Elem()
					if elem.Kind() != goir.TypeArray || elem.Elem().Size() <= 0 {
						return false
					}
				}
			case goir.OpGlobalAddr:
				sym := cv.SymName()
				if !strings.HasPrefix(sym, "runtime.") || strings.Contains(sym, "$") {
					return false
				}
			case goir.OpFuncAddr, goir.OpMakeClosure, goir.OpMakeIface, goir.OpTypeAssert:
				return false
			case goir.OpCall:
				sym := cv.SymName()
				if sym == "" || strings.Contains(sym, "$") {
					return false
				}
				if !strings.HasPrefix(sym, "runtime.") && !rtcontract.IsCrossPkgInlineRuntimeSym(sym) {
					return false
				}
			}
		}
		for ci := range cb.NumControls() {
			if erasedLoads[cb.Control(ci)] {
				return false
			}
		}
	}
	return true
}

// tryCloneErasedRuntimeInst rewrites OpLoad/OpSelectN on erased runtime structs,
// OpFieldAddr, OpIndexAddr, and identity OpConvert on erased runtime pointers
// into byte-offset OpPtrAdd operations so zero unexported runtime types enter
// caller packages or RTTI.
func tryCloneErasedRuntimeInst(
	typeIdx *goir.TypeMapper,
	typeMemo map[goir.TypeID]goir.TypeID,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	v goir.Value,
	args []ssa.ValueID,
	lookup func(ssa.ValueID) ssa.ValueID,
	dbg *inlineDebugCtx,
) (ssa.ValueID, bool, error) {
	switch v.Op() {
	case goir.OpLoad:
		if v.NumArgs() >= 1 && isUnexportedRuntimeComposite(v.Type()) &&
			v.Type().Kind() == goir.TypeStruct && isErasedRuntimePtr(v.Arg(0).Type()) {
			// Deferred to each OpSelectN field extraction (emits a targeted field load).
			return args[0], true, nil
		}

	case goir.OpSelectN:
		if v.NumArgs() == 1 && v.Arg(0).Op() == goir.OpLoad &&
			isUnexportedRuntimeComposite(v.Arg(0).Type()) && v.Arg(0).Type().Kind() == goir.TypeStruct {
			srcLoad := v.Arg(0)
			fd := srcLoad.Type().Field(int(v.AuxInt()))
			uptrTID := typeIdx.FindOrAddBasicType(goir.TypeUintptr)
			unsafePtrTID := typeIdx.FindOrAddBasicType(goir.TypeUnsafePtr)
			fldTID, err := mapRuntimeType(typeIdx, v.Type(), typeMemo)
			if err != nil {
				return ssa.NoValue, true, err
			}
			ptrID := lookup(srcLoad.ArgID(0))
			if fd.Offset != 0 {
				offV := fb.AddConstInt(blk, uptrTID, fd.Offset)
				p := fb.Block(blk).AddOp(goir.OpPtrAdd, unsafePtrTID, ssa.NoValue, 0, 0, 0, ptrID, offV)
				stampDebug(fb, p.ID(), v, dbg)
				ptrID = p.ID()
			}
			ptrFldTID := typeIdx.FindOrAddPointerType(fldTID)
			fldPtr := fb.Block(blk).AddOp(goir.OpConvert, ptrFldTID, ssa.NoValue, 0, 0, ptrFldTID, ptrID)
			stampDebug(fb, fldPtr.ID(), v, dbg)
			loaded := fb.Block(blk).AddOp(goir.OpLoad, fldTID, lookup(srcLoad.MemoryArg()), 0, 0, 0, fldPtr.ID())
			stampDebug(fb, loaded.ID(), v, dbg)
			return loaded.ID(), true, nil
		}

	case goir.OpFieldAddr:
		if v.NumArgs() < 1 || !isErasedRuntimePtr(v.Arg(0).Type()) {
			return ssa.NoValue, false, nil
		}
		fd := v.Arg(0).Type().Elem().Field(int(v.AuxInt()))
		uptrTID := typeIdx.FindOrAddBasicType(goir.TypeUintptr)
		unsafePtrTID := typeIdx.FindOrAddBasicType(goir.TypeUnsafePtr)
		dstTID, err := mapRuntimeType(typeIdx, v.Type(), typeMemo)
		if err != nil {
			return ssa.NoValue, true, err
		}
		ptrID := args[0]
		if fd.Offset != 0 {
			offV := fb.AddConstInt(blk, uptrTID, fd.Offset)
			p := fb.Block(blk).AddOp(goir.OpPtrAdd, unsafePtrTID, ssa.NoValue, 0, 0, 0, ptrID, offV)
			stampDebug(fb, p.ID(), v, dbg)
			ptrID = p.ID()
		}
		if dstTID != unsafePtrTID {
			conv := fb.Block(blk).AddOp(goir.OpConvert, dstTID, ssa.NoValue, 0, 0, dstTID, ptrID)
			stampDebug(fb, conv.ID(), v, dbg)
			return conv.ID(), true, nil
		}
		return ptrID, true, nil

	case goir.OpIndexAddr:
		if v.NumArgs() < 2 || !isErasedRuntimePtr(v.Arg(0).Type()) {
			return ssa.NoValue, false, nil
		}
		stride := v.Arg(0).Type().Elem().Elem().Size()
		uptrTID := typeIdx.FindOrAddBasicType(goir.TypeUintptr)
		unsafePtrTID := typeIdx.FindOrAddBasicType(goir.TypeUnsafePtr)
		dstTID, err := mapRuntimeType(typeIdx, v.Type(), typeMemo)
		if err != nil {
			return ssa.NoValue, true, err
		}
		idxID := args[1]
		if v.Arg(1).Type().Kind() != goir.TypeUintptr {
			c := fb.Block(blk).AddOp(goir.OpConvert, uptrTID, ssa.NoValue, 0, 0, uptrTID, idxID)
			stampDebug(fb, c.ID(), v, dbg)
			idxID = c.ID()
		}
		strideV := fb.AddConstInt(blk, uptrTID, stride)
		byteOff := fb.Block(blk).AddOp(goir.OpMul, uptrTID, ssa.NoValue, 0, 0, 0, idxID, strideV)
		stampDebug(fb, byteOff.ID(), v, dbg)
		p := fb.Block(blk).AddOp(goir.OpPtrAdd, unsafePtrTID, ssa.NoValue, 0, 0, 0, args[0], byteOff.ID())
		stampDebug(fb, p.ID(), v, dbg)
		ptrID := p.ID()
		if dstTID != unsafePtrTID {
			conv := fb.Block(blk).AddOp(goir.OpConvert, dstTID, ssa.NoValue, 0, 0, dstTID, ptrID)
			stampDebug(fb, conv.ID(), v, dbg)
			return conv.ID(), true, nil
		}
		return ptrID, true, nil

	case goir.OpConvert:
		if v.NumArgs() == 1 && v.IsPure() && isErasedRuntimePtr(v.Type()) {
			srcT := v.Arg(0).Type()
			if srcT.Kind() == goir.TypeUnsafePtr || isErasedRuntimePtr(srcT) {
				return args[0], true, nil
			}
		}
	}
	return ssa.NoValue, false, nil
}

// computeCalleeFrontiers computes dominance frontiers for callee without
// mutating cdt so a cached shared DomTree remains safe for concurrent readers.
func computeCalleeFrontiers(callee goir.Func, cdt *ssa.DomTree) [][]ssa.BlockID {
	n := callee.NumBlocks()
	rpo := cdt.RPO()
	reachable := make([]bool, n)
	for _, b := range rpo {
		reachable[b] = true
	}
	df := make([][]ssa.BlockID, n)
	hasEdge := make([]map[ssa.BlockID]bool, n)
	for _, b := range rpo {
		cb := callee.Block(b)
		if cb.NumPreds() < 2 {
			continue
		}
		idomB := cdt.IDom(b)
		for i := range cb.NumPreds() {
			p := cb.Pred(i)
			if uint64(p) >= uint64(n) || !reachable[p] {
				continue
			}
			runner := p
			for runner != ssa.NoBlock && runner != idomB {
				if hasEdge[runner] == nil {
					hasEdge[runner] = make(map[ssa.BlockID]bool)
				}
				if !hasEdge[runner][b] {
					hasEdge[runner][b] = true
					df[runner] = append(df[runner], b)
				}
				parent := cdt.IDom(runner)
				if runner == parent {
					break
				}
				runner = parent
			}
		}
	}
	return df
}

// funcHasWriteBarrierOp reports whether fn contains any operation whose LIR
// lowering depends on the enclosing function's //go:nowritebarrier* policy.
func funcHasWriteBarrierOp(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op() {
			case goir.OpStore:
				if v.NumArgs() >= 2 && v.Arg(1).Type().HasPointers() {
					return true
				}
			case goir.OpSliceAppend, goir.OpSliceCopy:
				if v.NumArgs() >= 1 {
					if st := v.Arg(0).Type(); st.Kind() == goir.TypeSlice && st.Elem().HasPointers() {
						return true
					}
				}
			case goir.OpMemZero:
				if v.NumArgs() >= 1 {
					st := v.Arg(0).Type()
					if (st.Kind() == goir.TypeSlice || st.Kind() == goir.TypePointer) && st.Elem().HasPointers() {
						return true
					}
				}
			case goir.OpDeferPush, goir.OpMapAssign, goir.OpMakeClosure, goir.OpMakeIface:
				return true
			case goir.OpCall:
				switch v.SymName() {
				case "runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange",
					"runtime.rtMemclrHasPointers", "runtime.rtAtomicStorePtrWB", "runtime.rtAtomicStoreRelaxedPtrWB":
					return true
				}
			}
		}
	}
	return false
}

func countNonLoopDirectCalls(caller goir.Func, dt *ssa.DomTree, liveBlks []bool, loopInfo goir.LoopInfo) map[string]int {
	var counts map[string]int
	for _, bid := range dt.RPO() {
		if !liveBlks[bid] || loopInfo.IsInLoop(bid) {
			continue
		}
		b := caller.Block(bid)
		for vi := range b.NumValues() {
			v := caller.Value(b.ValueID(vi))
			if v.Op() == goir.OpCall {
				if counts == nil {
					counts = make(map[string]int, 8)
				}
				counts[v.SymName()]++
			}
		}
	}
	return counts
}

// funcHasOpAlloc reports whether fn contains any goir.OpAlloc instruction.
// Package runtime relies on //go:nosplit functions never being coroutine-split
// (escape/suspend.go), so inlining a //go:nosplit callee with OpAlloc into a
// non-nosplit runtime caller could promote stack-local syscall structs to heap
// allocations inside entersyscallblock/exitsyscall windows.
func funcHasOpAlloc(fn goir.Func) bool {
	if fn.HasFeature(goir.FeatHasStackAlloc) {
		return true
	}
	if !fn.HasFeature(goir.FeatHasAllocSite) {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if fn.Value(b.ValueID(vi)).Op() == goir.OpAlloc {
				return true
			}
		}
	}
	return false
}

func calleeHasExplicitPanic(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == goir.BlockExit {
			return true
		}
		for vi := range b.NumValues() {
			if fn.Value(b.ValueID(vi)).Op() == goir.OpPanic {
				return true
			}
		}
	}
	return false
}

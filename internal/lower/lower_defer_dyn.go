package lower

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// useDynamicDefer reports whether fl must allocate heap defer records in a
// linked list (headed at fl.deferMask) instead of static open-coded stack
// slots. Dynamic records are required whenever a function has >64 defer push
// sites or any OpDeferPush lies inside a CFG loop (e.g. defer inside `for`).
func (fl *funcLowerer) useDynamicDefer() bool {
	if len(fl.defers) == 0 {
		return false
	}
	if len(fl.defers) > 64 {
		return true
	}
	nBlks := fl.goFn.NumBlocks()
	if nBlks == 0 {
		return false
	}
	checked := make([]bool, nBlks)
	visited := make([]bool, nBlks)
	var queue []ssa.BlockID
	for vid := range fl.deferByGoIRVal {
		start := fl.goFn.Value(vid).BlockID()
		if int(start) < 0 || int(start) >= nBlks || checked[start] {
			continue
		}
		checked[start] = true
		clear(visited)
		queue = queue[:0]
		gb0 := fl.goFn.BlockAt(int(start))
		for si := range gb0.NumSuccs() {
			succ := gb0.Succ(si)
			if succ == start {
				return true
			}
			if int(succ) >= 0 && int(succ) < nBlks && !visited[succ] {
				visited[succ] = true
				queue = append(queue, succ)
			}
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			gb := fl.goFn.BlockAt(int(cur))
			for si := range gb.NumSuccs() {
				succ := gb.Succ(si)
				if succ == start {
					return true
				}
				if int(succ) >= 0 && int(succ) < nBlks && !visited[succ] {
					visited[succ] = true
					queue = append(queue, succ)
				}
			}
		}
	}
	return false
}

// deferRecLayout computes the heap record layout `{next ptr, siteID word,
// arg0..argN}` and interns its synthetic GC RTTI descriptor for defer site idx.
func (fl *funcLowerer) deferRecLayout(idx int) (argOffs []int64, totalSize int64, rttiSym string) {
	d := fl.defers[idx]
	ws := fl.tl.wordSize
	off := 2 * ws // offset 0: next (*deferRec), offset ws: siteID (word)
	argOffs = make([]int64, len(d.argTypes))
	maxPtrWord := int64(0) // word 0 (next) is always a GC pointer.
	var ptrWords []int64
	ptrWords = append(ptrWords, 0)

	for ai, at := range d.argTypes {
		if at.Size() > maxStackSlotBytes {
			off = alignUp(off, fl.tl.addrSize)
			argOffs[ai] = off
			w := off / ws
			ptrWords = append(ptrWords, w)
			if w > maxPtrWord {
				maxPtrWord = w
			}
			off += fl.tl.addrSize
			continue
		}
		off = alignUp(off, max(at.Align(), 1))
		argOffs[ai] = off
		if at.HasPointers() {
			goir.VisitPtrWords(at, off, ws, func(w int64) {
				ptrWords = append(ptrWords, w)
				if w > maxPtrWord {
					maxPtrWord = w
				}
			})
		}
		off += at.Size()
	}
	totalSize = alignUp(max(off, 2*ws), ws)
	ptrBytes := (maxPtrWord + 1) * ws
	bitmap := make([]byte, max(((maxPtrWord+1)+7)/8, 1))
	for _, w := range ptrWords {
		if w >= 0 && int(w/8) < len(bitmap) {
			bitmap[w/8] |= 1 << (w % 8)
		}
	}
	h := sha256.New()
	var hdr [24]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(ws))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(totalSize))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(ptrBytes))
	h.Write(hdr[:])
	h.Write(bitmap)
	sym := "rtti.llgo.defer." + hex.EncodeToString(h.Sum(nil)[:12])
	rttiSym = fl.pl.internSyntheticGCRTTI(sym, totalSize, ptrBytes, bitmap)
	return argOffs, totalSize, rttiSym
}

func (fl *funcLowerer) emitPtrFieldStoreWithBarrier(blk ssa.BlockID, dstPtr, ptrVal ssa.ValueID) {
	if fl.pl.opts.GCCaps.NeedsWriteBarrier &&
		!fl.noWBSet[dstPtr] && !fl.stackAllocSet[dstPtr] &&
		!fl.suppressWriteBarrier() {
		wb := fl.lirFn.AddValue(blk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrier", dstPtr, ptrVal)
		fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
	}
	_ = fl.lirFn.AddValue(blk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", dstPtr, ptrVal)
}

// uniqueDynamicDeferSites deduplicates dynamic defer push sites that invoke
// the exact same callee symbol with identical GoIR argument types so functions
// with many repeated loop defers emit one dispatch case instead of N.
func (fl *funcLowerer) uniqueDynamicDeferSites() (siteOf []int, reps []int) {
	siteOf = make([]int, len(fl.defers))
	seen := make(map[string]int, len(fl.defers))
	var key strings.Builder
	for i, d := range fl.defers {
		key.Reset()
		key.WriteString(d.sym)
		for _, at := range d.argTypes {
			fmt.Fprintf(&key, "|%d", at.ID())
		}
		key.WriteByte('>')
		for _, rt := range d.resTypes {
			fmt.Fprintf(&key, "|%d", rt.ID())
		}
		k := key.String()
		if id, ok := seen[k]; ok {
			siteOf[i] = id
			continue
		}
		id := len(reps)
		seen[k] = id
		siteOf[i] = id
		reps = append(reps, i)
	}
	return siteOf, reps
}

func (fl *funcLowerer) lowerDeferPushDynamic(v goir.Value, idx int) error {
	d := fl.defers[idx]
	for _, at := range d.argTypes {
		if at.IsNotInHeap() && at.Size() > 0 {
			return fl.notInHeapAllocErr(at)
		}
	}
	siteOf, _ := fl.uniqueDynamicDeferSites()
	argOffs, totalSize, rttiSym := fl.deferRecLayout(idx)
	ws := fl.tl.wordSize

	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, totalSize, "")
	rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
	rec := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
	fl.setValDebug(rec, v)
	fl.lirFn.Value(rec).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(rec, nil)
	fl.meta.rootInput.GCRoots[rec] = true

	sitePtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, ws, "", rec)
	siteVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, int64(siteOf[idx]), "")
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, ws, "", sitePtr, siteVal)

	for ai, at := range d.argTypes {
		av := fl.getVal(v.ArgID(ai))
		dst := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, argOffs[ai], "", rec)
		if at.Size() > maxStackSlotBytes {
			buf := fl.emitHeapTempAlloc(fl.curBlk, at, v)
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, at.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(at.Align(), 1), "", buf, av, sz)
			fl.emitPtrFieldStoreWithBarrier(fl.curBlk, dst, buf)
		} else if at.Size() > 0 {
			fl.emitHeapStoreWithBarrier(dst, av, at, max(at.Align(), 1))
		}
	}

	oldHead := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fl.deferMask)
	fl.emitPtrFieldStoreWithBarrier(fl.curBlk, rec, oldHead)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.deferMask, rec)

	if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		physT, err := fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
		switch physT {
		case fl.tl.ptrT:
			fl.bindSingleOrTuple(v, fl.deferMask)
		default:
			fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, ""))
		}
	}
	return nil
}

// emitDeferInvoke emits one deferred call (direct or indirect funcval) with
// BlockInvoke unwind protection, routing normal completion (and caught nested
// recordDeferEntry extracts argument and discarded result types for an
// OpDeferPush instruction and pre-allocates any scratch sret buffer needed
// when invoking a non-void deferred callee with an sret return convention.
func (fl *funcLowerer) recordDeferEntry(v goir.Value, allocSlot func(size, align int64, name string) ssa.ValueID) error {
	fl.hasDefer = true
	idx := len(fl.defers)
	sym := v.SymName()
	argTypes := make([]goir.Type, v.NumArgs())
	for i := range argTypes {
		argTypes[i] = v.Arg(i).Type()
	}
	var resTypes []goir.Type
	extractRes := func(ft goir.Type) {
		if ft.Valid() && ft.Kind() == goir.TypeFunc && ft.NumResults() > 0 {
			resTypes = make([]goir.Type, ft.NumResults())
			for i := range resTypes {
				resTypes[i] = ft.Result(i)
			}
		}
	}
	if v.AuxType() != 0 {
		extractRes(fl.pl.pkg.Type(v.AuxType()))
	} else if sym == "" && len(argTypes) >= 1 && argTypes[0].Kind() == goir.TypeFunc {
		extractRes(argTypes[0])
	} else if sym != "" {
		if callee := fl.pl.pkg.Func(sym); callee.Valid() {
			extractRes(callee.Sig())
		}
	}
	var sretSlot ssa.ValueID
	if len(resTypes) > 0 {
		sigArgTypes := argTypes
		if sym == "" && len(argTypes) >= 1 {
			sigArgTypes = argTypes[1:]
		} else if sym != "" && len(argTypes) >= 1 && argTypes[0].Kind() == goir.TypeFunc {
			if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().NumParams() == len(argTypes)-1 {
				sigArgTypes = argTypes[1:]
			}
		}
		ls, err := fl.tl.lowerCallSig(sigArgTypes, resTypes, directive.CallConvGo, false)
		if err != nil {
			return err
		}
		if ls.hasSRet {
			sretSlot = allocSlot(ls.sretSize, ls.sretAlign, fmt.Sprintf("defer_sret_%d", idx))
		}
	}
	fl.defers = append(fl.defers, deferEntry{
		bit:      uint(idx),
		sym:      sym,
		argTypes: argTypes,
		resTypes: resTypes,
		argSlots: make([]ssa.ValueID, len(argTypes)),
		sretSlot: sretSlot,
	})
	fl.deferByGoIRVal[v.ID()] = idx
	return nil
}

// emitDeferInvoke emits a single deferred call with BlockInvoke unwind
// protection, routing panics to routeUnwindToDeferDrain (or collecting caught
// panics when activeEx != ssa.NoValue) to bNorm. It returns the exception
// values entering bNorm in exact SetBlock predecessor order.
func (fl *funcLowerer) emitDeferInvoke(
	bStart ssa.BlockID,
	d deferEntry,
	callArgs []ssa.ValueID,
	bNorm ssa.BlockID,
	activeEx ssa.ValueID,
) ([]ssa.ValueID, error) {
	var dc ssa.ValueID
	var sigArgTypes []goir.Type
	var normExIn []ssa.ValueID
	bCallBlk := bStart

	var ls loweredSig
	var err error
	if d.sym == "" && len(callArgs) >= 1 {
		if len(d.argTypes) > 1 {
			sigArgTypes = d.argTypes[1:]
		}
		ls, err = fl.tl.lowerCallSig(sigArgTypes, d.resTypes, directive.CallConvGo, false)
		if err != nil {
			return nil, err
		}
		fnVal := callArgs[0]
		nilPtr := fl.lirFn.AddValue(bStart, lir.OpConstNull, fl.tl.ptrT, 0, "")
		isNil := fl.lirFn.AddValue(bStart, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", fnVal, nilPtr)
		bNilTrap := fl.lirFn.AddBlock()
		bCallBlk = fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bStart, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bNilTrap, bCallBlk})

		nilCall := fl.lirFn.AddValue(bNilTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.panicNil")
		fl.lirFn.Value(nilCall).AddFlags(lir.FlagCold)
		fl.markSafepoint(nilCall, nil)
		bNilNorm := fl.lirFn.AddBlock()
		bLPadNil := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bNilTrap, lir.BlockInvoke, []ssa.ValueID{nilCall}, []ssa.BlockID{bNilNorm, bLPadNil})
		fl.lirFn.SetBlock(bNilNorm, lir.BlockUnreachable, nil, nil)
		exNil := fl.lirFn.AddValue(bLPadNil, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		entNil := fl.lirFn.AddValue(bLPadNil, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, exNil)
		fl.lirFn.Value(entNil).AddFlags(lir.FlagNoUnwind)
		if activeEx == ssa.NoValue {
			fl.routeUnwindToDeferDrain(bLPadNil, exNil)
		} else {
			fl.lirFn.SetBlock(bLPadNil, lir.BlockPlain, nil, []ssa.BlockID{bNorm})
			normExIn = append(normExIn, exNil)
		}

		codePtr := fl.lirFn.AddValue(bCallBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
		setCtx := fl.lirFn.AddValue(bCallBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
		fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
		indirectArgs := make([]ssa.ValueID, 0, len(callArgs)+ls.paramOffset)
		indirectArgs = append(indirectArgs, codePtr)
		if ls.hasSRet {
			indirectArgs = append(indirectArgs, d.sretSlot)
		}
		indirectArgs = append(indirectArgs, callArgs[1:]...)
		dc = fl.lirFn.AddValue(bCallBlk, lir.OpCallIndirect, fl.callResultType(ls), int64(ls.sig.CallConv), "", indirectArgs...)
	} else {
		actualArgs := callArgs
		sigArgTypes = d.argTypes
		if len(callArgs) >= 1 && d.argTypes[0].Kind() == goir.TypeFunc {
			if callee := fl.pl.pkg.Func(d.sym); callee.Valid() && callee.Sig().NumParams() == len(callArgs)-1 {
				setCtx := fl.lirFn.AddValue(bStart, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", callArgs[0])
				fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
				actualArgs = callArgs[1:]
				sigArgTypes = d.argTypes[1:]
			}
		}
		ls, err = fl.tl.lowerCallSig(sigArgTypes, d.resTypes, directive.CallConvGo, false)
		if err != nil {
			return nil, err
		}
		if ls.hasSRet {
			withSRet := make([]ssa.ValueID, 0, 1+len(actualArgs))
			withSRet = append(withSRet, d.sretSlot)
			withSRet = append(withSRet, actualArgs...)
			actualArgs = withSRet
		}
		dc = fl.lirFn.AddValue(bStart, lir.OpCall, fl.callResultType(ls), int64(ls.sig.CallConv), d.sym, actualArgs...)
	}

	if ls.needsCallSig() {
		fl.lirFn.SetCallSig(dc, ls.sig)
	}
	fl.markSafepoint(dc, nil)

	bLPad := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bCallBlk, lir.BlockInvoke, []ssa.ValueID{dc}, []ssa.BlockID{bNorm, bLPad})
	if activeEx != ssa.NoValue {
		normExIn = append(normExIn, activeEx)
	}

	exNew := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
	ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, exNew)
	fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
	if activeEx == ssa.NoValue {
		fl.routeUnwindToDeferDrain(bLPad, exNew)
	} else {
		fl.lirFn.SetBlock(bLPad, lir.BlockPlain, nil, []ssa.BlockID{bNorm})
		normExIn = append(normExIn, exNew)
	}
	return normExIn, nil
}

// emitDeferDrainDynamic pops heap defer records from *fl.deferMask in LIFO
// order and dispatches each site ID with BlockInvoke unwind protection.
func (fl *funcLowerer) emitDeferDrainDynamic(blk ssa.BlockID, activeEx ssa.ValueID) (ssa.BlockID, ssa.ValueID, error) {
	ws := fl.tl.wordSize
	bLoop := fl.lirFn.AddBlock()
	bPop := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()

	fl.lirFn.SetBlock(blk, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	loopEx := activeEx
	if activeEx != ssa.NoValue {
		loopEx = fl.lirFn.AddValue(bLoop, lir.OpPhi, fl.tl.ptrT, 0, "")
	}
	node := fl.lirFn.AddValue(bLoop, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fl.deferMask)
	fl.meta.rootInput.GCRoots[node] = true
	nilPtr := fl.lirFn.AddValue(bLoop, lir.OpConstNull, fl.tl.ptrT, 0, "")
	isNil := fl.lirFn.AddValue(bLoop, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", node, nilPtr)
	fl.lirFn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bDone, bPop})

	// Pop head BEFORE executing the deferred call to prevent re-entry on panic.
	nextNode := fl.lirFn.AddValue(bPop, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", node)
	_ = fl.lirFn.AddValue(bPop, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.deferMask, nextNode)

	_, reps := fl.uniqueDynamicDeferSites()
	caseBlks := make([]ssa.BlockID, len(reps))
	for i := range reps {
		caseBlks[i] = fl.lirFn.AddBlock()
	}
	if len(reps) == 1 {
		fl.lirFn.SetBlock(bPop, lir.BlockPlain, nil, []ssa.BlockID{caseBlks[0]})
	} else {
		sitePtr := fl.lirFn.AddValue(bPop, lir.OpFieldPtr, fl.tl.ptrT, ws, "", node)
		siteID := fl.lirFn.AddValue(bPop, lir.OpLoad, fl.tl.wordT, ws, "", sitePtr)
		bBad := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bBad, lir.BlockUnreachable, nil, nil)
		// BlockSwitch format: Controls=[tag], Succs=[default, case0..N-1], Cases=[0..N-1].
		succs := make([]ssa.BlockID, 1+len(reps))
		cases := make([]int64, len(reps))
		succs[0] = bBad
		for i := range reps {
			cases[i] = int64(i)
			succs[1+i] = caseBlks[i]
		}
		fl.lirFn.SetBlock(bPop, lir.BlockSwitch, []ssa.ValueID{siteID}, succs, cases...)
	}

	bStepTarget := bLoop
	var afterStepExIn []ssa.ValueID
	if activeEx != ssa.NoValue {
		bStepTarget = fl.lirFn.AddBlock()
	}

	for ci, repIdx := range reps {
		d := fl.defers[repIdx]
		bc := caseBlks[ci]
		argOffs, _, _ := fl.deferRecLayout(repIdx)
		callArgs := make([]ssa.ValueID, len(d.argTypes))
		for ai, at := range d.argTypes {
			fp := fl.lirFn.AddValue(bc, lir.OpFieldPtr, fl.tl.ptrT, argOffs[ai], "", node)
			if at.Size() > maxStackSlotBytes {
				ptr := fl.lirFn.AddValue(bc, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fp)
				fl.meta.rootInput.GCRoots[ptr] = true
				callArgs[ai] = ptr
			} else if isLargeAggregate(at) {
				callArgs[ai] = fp
			} else if at.Size() == 0 {
				physT, err := fl.tl.lowerSSAType(at.ID())
				if err != nil {
					return 0, ssa.NoValue, err
				}
				callArgs[ai] = fl.lirFn.AddValue(bc, lir.OpConstZero, physT, 0, "")
			} else {
				physT, err := fl.tl.lowerSSAType(at.ID())
				if err != nil {
					return 0, ssa.NoValue, err
				}
				val := fl.lirFn.AddValue(bc, lir.OpLoad, physT, max(at.Align(), 1), "", fp)
				if at.HasPointers() {
					fl.registerGCRoot(val, at.ID())
				}
				callArgs[ai] = val
			}
		}
		exIns, err := fl.emitDeferInvoke(bc, d, callArgs, bStepTarget, loopEx)
		if err != nil {
			return 0, ssa.NoValue, err
		}
		afterStepExIn = append(afterStepExIn, exIns...)
	}

	if activeEx != ssa.NoValue {
		stepEx := fl.lirFn.AddValue(bStepTarget, lir.OpPhi, fl.tl.ptrT, 0, "", afterStepExIn...)
		fl.lirFn.SetBlock(bStepTarget, lir.BlockPlain, nil, []ssa.BlockID{bLoop})
		fl.lirFn.SetValueArgs(loopEx, activeEx, stepEx)
		return bDone, loopEx, nil
	}
	return bDone, ssa.NoValue, nil
}

func isDeferChainEntry(d deferEntry) bool {
	return strings.HasSuffix(d.sym, "$deferChain") && len(d.argTypes) == 1
}

// emitDeferChainDrain inlines draining a `*unsafe.Pointer` head of
// `struct { fn func(); next unsafe.Pointer }` directly in fl's own defer drain
// loop so `recover()` runs directly in fl's frame and nested panics continue
// draining remaining chain entries.
func (fl *funcLowerer) emitDeferChainDrain(
	bStart ssa.BlockID,
	headPtr ssa.ValueID,
	bit uint,
	bNext ssa.BlockID,
	activeEx ssa.ValueID,
) (ssa.ValueID, error) {
	ws := fl.tl.wordSize
	bLoop := fl.lirFn.AddBlock()
	bStep := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()

	fl.lirFn.SetBlock(bStart, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	loopEx := activeEx
	if activeEx != ssa.NoValue {
		loopEx = fl.lirFn.AddValue(bLoop, lir.OpPhi, fl.tl.ptrT, 0, "")
	}
	node := fl.lirFn.AddValue(bLoop, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", headPtr)
	fl.meta.rootInput.GCRoots[node] = true
	nilPtr := fl.lirFn.AddValue(bLoop, lir.OpConstNull, fl.tl.ptrT, 0, "")
	isNil := fl.lirFn.AddValue(bLoop, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", node, nilPtr)
	fl.lirFn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bDone, bStep})

	// Pop node from *headPtr BEFORE calling node.fn() so panics never re-enter it.
	nextPtr := fl.lirFn.AddValue(bStep, lir.OpFieldPtr, fl.tl.ptrT, ws, "", node)
	nextNode := fl.lirFn.AddValue(bStep, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", nextPtr)
	fl.emitPtrFieldStoreWithBarrier(bStep, headPtr, nextNode)

	fnVal := fl.lirFn.AddValue(bStep, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", node)
	fl.meta.rootInput.GCRoots[fnVal] = true

	bStepTarget := bLoop
	if activeEx != ssa.NoValue {
		bStepTarget = fl.lirFn.AddBlock()
	}
	exIns, err := fl.emitDeferInvoke(bStep, deferEntry{sym: ""}, []ssa.ValueID{fnVal}, bStepTarget, loopEx)
	if err != nil {
		return ssa.NoValue, err
	}
	if activeEx != ssa.NoValue {
		stepEx := fl.lirFn.AddValue(bStepTarget, lir.OpPhi, fl.tl.ptrT, 0, "", exIns...)
		fl.lirFn.SetBlock(bStepTarget, lir.BlockPlain, nil, []ssa.BlockID{bLoop})
		fl.lirFn.SetValueArgs(loopEx, activeEx, stepEx)
	}

	// Clear deferMask bit ONLY after the chain is completely drained so a
	// normal-path panic inside a deferred call still drains remaining chain nodes
	// in finalizeDeferUnwindDrain.
	curMask := fl.lirFn.AddValue(bDone, lir.OpLoad, fl.tl.i64T, fl.tl.i64Align, "", fl.deferMask)
	clearMask := fl.lirFn.AddValue(bDone, lir.OpConstInt, fl.tl.i64T, ^(int64(1) << bit), "")
	newMask := fl.lirFn.AddValue(bDone, lir.OpAnd, fl.tl.i64T, 0, "", curMask, clearMask)
	_ = fl.lirFn.AddValue(bDone, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, newMask)
	fl.lirFn.SetBlock(bDone, lir.BlockPlain, nil, []ssa.BlockID{bNext})
	return loopEx, nil
}

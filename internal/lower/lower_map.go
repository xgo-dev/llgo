package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// mapIterStructSize returns the exact byte size of Go 1.24+ internal/runtime/maps.Iter
// across LP64/Wasm32 (96B, wordSize=8) and ILP32 (64B, wordSize=4).
func (fl *funcLowerer) mapIterStructSize() int64 {
	return 8*fl.tl.wordSize + 32
}

// mapIterBufSize adds an 8-byte tail after maps.Iter holding a 1-byte started
// flag so OpMapIterInit + OpMapIterNext matches mapiterinit's eager first step
// without skipping entry 0 or advancing before the loop body runs.
func (fl *funcLowerer) mapIterBufSize() int64 {
	return fl.mapIterStructSize() + 8
}

type mapFastKeyKind uint8

const (
	mapKeyGeneric mapFastKeyKind = iota
	mapKeyFastStr
	mapKeyFast64
	mapKeyFast32
)

const mapMaxDirectBytes int64 = 128

func classifyMapKey(mapT, kt goir.Type, wordSize int64) mapFastKeyKind {
	if mapT.Valid() && mapT.Kind() == goir.TypeMap && !goir.IsFastNoUnwindMapLookup(mapT) {
		return mapKeyGeneric
	}
	if kt.Size() > mapMaxDirectBytes {
		return mapKeyGeneric
	}
	switch kt.Kind() {
	case goir.TypeString:
		return mapKeyFastStr
	case goir.TypeInt64, goir.TypeUint64:
		return mapKeyFast64
	case goir.TypeInt32, goir.TypeUint32:
		return mapKeyFast32
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		if wordSize == 8 {
			return mapKeyFast64
		}
		return mapKeyFast32
	default:
		return mapKeyGeneric
	}
}

func (k mapFastKeyKind) suffix() string {
	switch k {
	case mapKeyFastStr:
		return "_faststr"
	case mapKeyFast64:
		return "_fast64"
	case mapKeyFast32:
		return "_fast32"
	default:
		return ""
	}
}

const (
	// maxStackMapTotalBytes caps the combined stack-allocated maps.Map header
	// plus inline 8-slot SwissMap group well under a 4 KiB OS guard page.
	maxStackMapTotalBytes int64 = 2048

	// swissCtrlEmptyWord is the bit pattern 0x8080808080808080 (all 8 SwissMap
	// group control lanes initialized to ctrlEmpty = 0x80, endian-independent).
	swissCtrlEmptyWord int64 = -0x7f7f7f7f7f7f7f80
)

// stackMapHdrSize returns the exact byte size of Go 1.24+
// internal/runtime/maps.Map (48B on 64-bit, 32B on 32-bit).
func (fl *funcLowerer) stackMapHdrSize() int64 {
	return 16 + 4*fl.tl.wordSize
}

// stackMapDirPtrOffset returns the exact byte offset of maps.Map.dirPtr
// (16 on 64-bit, 12 on 32-bit), matching internStackMapHdrRTTI.
func (fl *funcLowerer) stackMapDirPtrOffset() int64 {
	return 8 + fl.tl.wordSize
}

func (fl *funcLowerer) allocMapEntrySlots(v goir.Value, allocSlot func(size, align int64, name string) ssa.ValueID) {
	var slots mapOpSlots
	switch v.Op() {
	case goir.OpMapMake:
		if v.HasFlag(goir.FlagStackMap) && !fl.pl.opts.Target.IsFreestanding() {
			mapT := fl.mapTypeOf(v)
			if grpSize, grpAlign, indirect := reflectdata.MapGroupLayout(mapT, fl.tl.wordSize, fl.tl.i64Align); grpSize > 0 && !indirect {
				hdrSize := fl.stackMapHdrSize()
				hdrAlign := max(fl.tl.wordSize, fl.tl.i64Align)
				slotAlign := max(hdrAlign, grpAlign)
				grpOff := alignUp(hdrSize, grpAlign)
				totalSize := grpOff + grpSize
				needGrpRoot := mapT.Key().HasPointers() || mapT.Elem().HasPointers()
				grpRTTI := reflectdata.MapGroupTypeSymbol(fl.pl.pkg.PkgPath(), mapT)
				if totalSize <= maxStackMapTotalBytes && (!needGrpRoot || fl.pl.seenGlobals[grpRTTI]) {
					slots.stackMap = allocSlot(totalSize, 0, fmt.Sprintf("stackmap_%d", v.ID()))
					if slotAlign > 1 {
						fl.lirFn.Value(slots.stackMap).AddFlags(lir.EncodeAlignFlag(slotAlign))
					}
					slots.stackGroupOff = grpOff
					slots.stackMapSize = totalSize
					hdrRTTI := fl.pl.internStackMapHdrRTTI()
					fl.registerRawStackRange(slots.stackMap, 0, hdrRTTI)
					if needGrpRoot {
						fl.registerRawStackRange(slots.stackMap, grpOff, grpRTTI)
					}
				}
			}
		}
	case goir.OpMapLookup:
		if v.NumArgs() >= 2 {
			kt := v.Arg(1).Type()
			if classifyMapKey(fl.mapTypeOf(v), kt, fl.tl.wordSize) == mapKeyGeneric && kt.Size() <= maxStackSlotBytes {
				slots.key = allocSlot(max(kt.Size(), 1), kt.Align(), fmt.Sprintf("mapkey_%d", v.ID()))
				fl.registerStackRange(slots.key, 0, kt)
			}
		}
		if resTypes := fl.dataResultTypes(v); len(resTypes) >= 1 && isLargeAggregate(resTypes[0]) && resTypes[0].Size() <= maxStackSlotBytes {
			slots.agg = allocSlot(resTypes[0].Size(), resTypes[0].Align(), fmt.Sprintf("mapelem_%d", v.ID()))
			fl.registerStackRange(slots.agg, 0, resTypes[0])
		}
	case goir.OpMapAssign, goir.OpMapDelete:
		if v.NumArgs() >= 2 {
			kt := v.Arg(1).Type()
			if classifyMapKey(fl.mapTypeOf(v), kt, fl.tl.wordSize) == mapKeyGeneric && kt.Size() <= maxStackSlotBytes {
				slots.key = allocSlot(max(kt.Size(), 1), kt.Align(), fmt.Sprintf("mapkey_%d", v.ID()))
				fl.registerStackRange(slots.key, 0, kt)
			}
		}
	case goir.OpMapIterInit:
		if v.NumArgs() < 2 {
			slots.iter = allocSlot(fl.mapIterBufSize(), 0, fmt.Sprintf("mapiter_%d", v.ID()))
		}
	case goir.OpMapIterNext:
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) >= 2 && isLargeAggregate(resTypes[1]) && resTypes[1].Size() <= maxStackSlotBytes {
			slots.iterKey = allocSlot(resTypes[1].Size(), resTypes[1].Align(), fmt.Sprintf("mapiterkey_%d", v.ID()))
			fl.registerStackRange(slots.iterKey, 0, resTypes[1])
		}
		if len(resTypes) >= 3 && isLargeAggregate(resTypes[2]) && resTypes[2].Size() <= maxStackSlotBytes {
			slots.iterVal = allocSlot(resTypes[2].Size(), resTypes[2].Align(), fmt.Sprintf("mapiterval_%d", v.ID()))
			fl.registerStackRange(slots.iterVal, 0, resTypes[2])
		}
	}
	fl.preMapSlots[v.ID()] = slots
}

func (fl *funcLowerer) mapTypeOf(v goir.Value) goir.Type {
	if v.AuxType() != 0 {
		if t := fl.pl.pkg.Type(v.AuxType()); t.Valid() && t.Kind() == goir.TypeMap {
			return t
		}
	}
	if v.NumArgs() > 0 {
		if t := v.Arg(0).Type(); t.Valid() && t.Kind() == goir.TypeMap {
			return t
		}
	}
	for _, rt := range fl.dataResultTypes(v) {
		if rt.Valid() && rt.Kind() == goir.TypeMap {
			return rt
		}
	}
	return goir.Type{}
}

func (fl *funcLowerer) mapTypeDescPtr(mapT goir.Type) ssa.ValueID {
	if mapT.Valid() {
		sym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), mapT)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
}

func (fl *funcLowerer) spillMapKey(valID ssa.ValueID, keyGo goir.Value) ssa.ValueID {
	slot := fl.preMapSlots[valID].key
	keyT := keyGo.Type()
	keyVal := fl.getVal(keyGo.ID())
	if slot == ssa.NoValue && isLargeAggregate(keyT) {
		return keyVal
	}
	if keyT.Size() > 0 {
		if isLargeAggregate(keyT) {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, keyT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(keyT.Align(), 1), "", slot, keyVal, sz)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(keyT.Align(), 1), "", slot, keyVal)
		}
	}
	return slot
}

func (fl *funcLowerer) emitMapCall(
	v goir.Value,
	sym string,
	retT lir.TypeID,
	safepoint bool,
	noUnwind bool,
	keepAlives []ssa.ValueID,
	args ...ssa.ValueID,
) ssa.ValueID {
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, retT, int64(lir.CCGo), sym, args...)
	fl.setValDebug(callID, v)
	if noUnwind {
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	}
	if safepoint {
		fl.markSafepoint(callID, keepAlives)
	}
	if fl.hasDefer && !noUnwind {
		if !safepoint {
			fl.markSafepoint(callID, keepAlives)
		}
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.getSharedDeferLPad()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bLPad})
		fl.curBlk = bNorm
	}
	return callID
}

func (fl *funcLowerer) loadMapSlotValue(blk ssa.BlockID, ptr ssa.ValueID, elemT goir.Type, aggSlot ssa.ValueID, src goir.Value) (ssa.ValueID, error) {
	if isLargeAggregate(elemT) {
		if aggSlot == ssa.NoValue {
			aggSlot = fl.emitHeapTempAlloc(blk, elemT, src)
		}
		sz := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.wordT, elemT.Size(), "")
		_ = fl.lirFn.AddValue(blk, lir.OpMemmove, fl.tl.voidT, max(elemT.Align(), 1), "", aggSlot, ptr, sz)
		return aggSlot, nil
	}
	physT, err := fl.tl.lowerSSAType(elemT.ID())
	if err != nil {
		return ssa.NoValue, err
	}
	if elemT.Size() == 0 {
		return fl.lirFn.AddValue(blk, lir.OpConstZero, physT, 0, ""), nil
	}
	return fl.lirFn.AddValue(blk, lir.OpLoad, physT, max(elemT.Align(), 1), "", ptr), nil
}

func (fl *funcLowerer) zeroMapSlotValue(blk ssa.BlockID, elemT goir.Type, aggSlot ssa.ValueID, src goir.Value) (ssa.ValueID, error) {
	if isLargeAggregate(elemT) {
		if aggSlot == ssa.NoValue {
			return fl.emitHeapTempAlloc(blk, elemT, src), nil
		}
		zB := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.i8T, 0, "")
		sz := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.wordT, elemT.Size(), "")
		_ = fl.lirFn.AddValue(blk, lir.OpMemset, fl.tl.voidT, max(elemT.Align(), 1), "", aggSlot, zB, sz)
		return aggSlot, nil
	}
	physT, err := fl.tl.lowerSSAType(elemT.ID())
	if err != nil {
		return ssa.NoValue, err
	}
	if fl.tl.cgu.Type(physT).Kind() == lir.PhysPtr {
		return fl.lirFn.AddValue(blk, lir.OpConstNull, physT, 0, ""), nil
	}
	return fl.lirFn.AddValue(blk, lir.OpConstZero, physT, 0, ""), nil
}

// lowerMapOp lowers Stage 2 GoIR OpMap* instructions to the exact Go 1.24+
// SwissMap runtime ABI (runtime.makemap, mapaccess1/2, mapassign, mapdelete,
// mapclear, maplen, mapiterinit, mapiternext).
func (fl *funcLowerer) lowerMapOp(v goir.Value) error {
	switch v.Op() {
	case goir.OpMapMake:
		return fl.lowerMapMake(v)
	case goir.OpMapLookup:
		return fl.lowerMapLookup(v)
	case goir.OpMapAssign:
		return fl.lowerMapAssign(v)
	case goir.OpMapDelete:
		return fl.lowerMapDelete(v)
	case goir.OpMapClear:
		return fl.lowerMapClear(v)
	case goir.OpMapLen:
		return fl.lowerMapLen(v)
	case goir.OpMapIterInit:
		return fl.lowerMapIterInit(v)
	case goir.OpMapIterNext:
		return fl.lowerMapIterNext(v)
	default:
		return fmt.Errorf("unexpected map op %s", v.Op())
	}
}

func (fl *funcLowerer) lowerMapMake(v goir.Value) error {
	rttiPtr := fl.mapTypeDescPtr(fl.mapTypeOf(v))
	var hintWord ssa.ValueID
	if v.NumArgs() >= 1 {
		hintWord = fl.coerceMakeSizeToWord(v.Arg(0), fl.getVal(v.ArgID(0)), 0)
	} else {
		hintWord = fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
	}
	slots := fl.preMapSlots[v.ID()]
	stackSlot := slots.stackMap
	mapArg := stackSlot
	if stackSlot != ssa.NoValue {
		// Zero the combined stack maps.Map header + inline 8-slot group on
		// every dynamic execution (including loop iterations reusing the entry
		// slot), initialize ctrlGroup = ctrlEmpty x 8, and point m.dirPtr at
		// the inline stack group before calling runtime.makemap.
		zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
		sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, slots.stackMapSize, "")
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, fl.tl.wordSize, "", stackSlot, zeroB, sz)

		grpPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, slots.stackGroupOff, "stackmap.group", stackSlot)
		fl.lirFn.Value(grpPtr).AddFlags(lir.FlagInBounds)
		ctrlEmpty := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i64T, swissCtrlEmptyWord, "")
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", grpPtr, ctrlEmpty)

		dirPtrField := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.stackMapDirPtrOffset(), "stackmap.dirPtr", stackSlot)
		fl.lirFn.Value(dirPtrField).AddFlags(lir.FlagInBounds)
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", dirPtrField, grpPtr)
	} else {
		mapArg = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	}
	callID := fl.emitMapCall(v, "runtime.makemap", fl.tl.ptrT, true, false, nil, rttiPtr, hintWord, mapArg)
	if stackSlot != ssa.NoValue {
		// Link callID to stackSlot so filterActiveStackRanges tracks every
		// subsequent map op on callID across blocks and loops while avoiding
		// an unnecessary scalar shadow-stack slot for the stack address itself.
		fl.registerBaseOf(callID, stackSlot)
	} else if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		fl.registerGCRoot(callID, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, callID)
	return nil
}

func (fl *funcLowerer) lowerMapLookup(v goir.Value) error {
	if v.NumArgs() < 2 {
		return fmt.Errorf("lower %s: OpMapLookup requires (map, key), got %d args", fl.goFn.Sym(), v.NumArgs())
	}
	mapT := fl.mapTypeOf(v)
	rttiPtr := fl.mapTypeDescPtr(mapT)
	mVal := fl.getVal(v.ArgID(0))
	keyGo := v.Arg(1)
	fastKind := classifyMapKey(mapT, keyGo.Type(), fl.tl.wordSize)
	var keyArg ssa.ValueID
	if fastKind != mapKeyGeneric {
		keyArg = fl.getVal(keyGo.ID())
	} else {
		keyArg = fl.spillMapKey(v.ID(), keyGo)
	}
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) == 0 {
		return nil
	}
	elemT := resTypes[0]
	aggSlot := fl.preMapSlots[v.ID()].agg
	// Fast SwissMap lookups (string/64-bit/32-bit integer keys) are read-only,
	// never allocate/GC, and never throw a recoverable panic. Generic lookups
	// dispatch through typ.Hasher/Equal and mapKeyError, so leave them unwindable.
	safepoint := fastKind == mapKeyGeneric
	noUnwind := fastKind != mapKeyGeneric

	if len(resTypes) >= 2 {
		sym := "runtime.mapaccess2" + fastKind.suffix()
		callID := fl.emitMapCall(v, sym, fl.tl.mapAccess2RetT, safepoint, noUnwind, nil, rttiPtr, mVal, keyArg)
		elemPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", callID)
		fl.registerBaseOf(elemPtr, mVal)
		okVal := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.i1T, 1, "", callID)
		elemVal, err := fl.loadMapSlotValue(fl.curBlk, elemPtr, elemT, aggSlot, v)
		if err != nil {
			return err
		}
		if elemT.HasPointers() && !isLargeAggregate(elemT) {
			fl.registerGCRoot(elemVal, elemT.ID())
		}
		fl.tupleResults[v.ID()] = []ssa.ValueID{elemVal, okVal}
		return nil
	}

	sym := "runtime.mapaccess1" + fastKind.suffix()
	elemPtr := fl.emitMapCall(v, sym, fl.tl.ptrT, safepoint, noUnwind, nil, rttiPtr, mVal, keyArg)
	fl.registerBaseOf(elemPtr, mVal)
	elemVal, err := fl.loadMapSlotValue(fl.curBlk, elemPtr, elemT, aggSlot, v)
	if err != nil {
		return err
	}
	if elemT.HasPointers() && !isLargeAggregate(elemT) {
		fl.registerGCRoot(elemVal, elemT.ID())
	}
	fl.bindSingleOrTuple(v, elemVal)
	return nil
}

func (fl *funcLowerer) lowerMapAssign(v goir.Value) error {
	if v.NumArgs() < 3 {
		return fmt.Errorf("lower %s: OpMapAssign requires (map, key, val), got %d args", fl.goFn.Sym(), v.NumArgs())
	}
	mapT := fl.mapTypeOf(v)
	rttiPtr := fl.mapTypeDescPtr(mapT)
	mVal := fl.getVal(v.ArgID(0))
	keyGo := v.Arg(1)
	keyVal := fl.getVal(keyGo.ID())
	fastKind := classifyMapKey(mapT, keyGo.Type(), fl.tl.wordSize)

	// Keep pointer-bearing keys rooted across runtime.mapassign in case map growth triggers GC.
	var ka []ssa.ValueID
	if fl.meta.rootInput.GCRoots[keyVal] {
		ka = append(ka, keyVal)
	}
	sym := "runtime.mapassign" + fastKind.suffix()
	var keyArg ssa.ValueID
	if fastKind != mapKeyGeneric {
		keyArg = keyVal
	} else {
		keyArg = fl.spillMapKey(v.ID(), keyGo)
	}
	elemPtr := fl.emitMapCall(v, sym, fl.tl.ptrT, true, false, ka, rttiPtr, mVal, keyArg)

	valGo := v.Arg(2)
	valLIR := fl.getVal(valGo.ID())
	valT := valGo.Type()
	if valT.Size() > 0 {
		align := max(valT.Align(), 1)
		if fl.freshSkipWB[v.ID()] {
			if isLargeAggregate(valT) {
				sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", elemPtr, valLIR, sz)
			} else {
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", elemPtr, valLIR)
			}
		} else if fl.freshPostOnlyWB[v.ID()] {
			if isLargeAggregate(valT) {
				sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", elemPtr, valLIR, sz)
			} else {
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", elemPtr, valLIR)
			}
			fl.emitFreshRangeWB(elemPtr, 0, valT.Size())
		} else {
			fl.emitHeapStoreWithBarrier(elemPtr, valLIR, valT, align)
		}
	}
	return nil
}

func (fl *funcLowerer) lowerMapDelete(v goir.Value) error {
	if v.NumArgs() < 2 {
		return fmt.Errorf("lower %s: OpMapDelete requires (map, key), got %d args", fl.goFn.Sym(), v.NumArgs())
	}
	mapT := fl.mapTypeOf(v)
	rttiPtr := fl.mapTypeDescPtr(mapT)
	mVal := fl.getVal(v.ArgID(0))
	keyGo := v.Arg(1)
	fastKind := classifyMapKey(mapT, keyGo.Type(), fl.tl.wordSize)
	if fastKind != mapKeyGeneric {
		_ = fl.emitMapCall(v, "runtime.mapdelete"+fastKind.suffix(), fl.tl.voidT, true, false, nil, rttiPtr, mVal, fl.getVal(keyGo.ID()))
		return nil
	}
	keyPtr := fl.spillMapKey(v.ID(), keyGo)
	_ = fl.emitMapCall(v, "runtime.mapdelete", fl.tl.voidT, true, false, nil, rttiPtr, mVal, keyPtr)
	return nil
}

func (fl *funcLowerer) lowerMapClear(v goir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("lower %s: OpMapClear requires (map), got 0 args", fl.goFn.Sym())
	}
	rttiPtr := fl.mapTypeDescPtr(fl.mapTypeOf(v))
	mVal := fl.getVal(v.ArgID(0))
	_ = fl.emitMapCall(v, "runtime.mapclear", fl.tl.voidT, true, false, nil, rttiPtr, mVal)
	return nil
}

func (fl *funcLowerer) lowerMapLen(v goir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("lower %s: OpMapLen requires (map), got 0 args", fl.goFn.Sym())
	}
	mVal := fl.getVal(v.ArgID(0))
	callID := fl.emitMapCall(v, "runtime.maplen", fl.tl.wordT, false, true, nil, mVal)
	fl.bindSingleOrTuple(v, callID)
	return nil
}

func (fl *funcLowerer) lowerMapIterInit(v goir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("lower %s: OpMapIterInit requires (map[, iterPtr]), got 0 args", fl.goFn.Sym())
	}
	rttiPtr := fl.mapTypeDescPtr(fl.mapTypeOf(v))
	mVal := fl.getVal(v.ArgID(0))
	var iterPtr ssa.ValueID
	var ka []ssa.ValueID
	if v.NumArgs() >= 2 {
		iterPtr = fl.getVal(v.ArgID(1))
		if fl.meta.rootInput.GCRoots[mVal] {
			ka = append(ka, mVal)
		}
	} else {
		iterPtr = fl.preMapSlots[v.ID()].iter
		zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
		sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, fl.mapIterBufSize(), "")
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, fl.tl.wordSize, "", iterPtr, zeroB, sz)
		fl.registerBaseOf(iterPtr, mVal)
	}
	_ = fl.emitMapCall(v, "runtime.mapiterinit", fl.tl.voidT, true, true, ka, rttiPtr, mVal, iterPtr)
	if len(fl.dataResultTypes(v)) > 0 {
		fl.bindSingleOrTuple(v, iterPtr)
	}
	return nil
}

func (fl *funcLowerer) lowerMapIterNext(v goir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("lower %s: OpMapIterNext requires (iterPtr), got 0 args", fl.goFn.Sym())
	}
	iterPtr := fl.getVal(v.ArgID(0))
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) == 0 {
		_ = fl.emitMapCall(v, "runtime.mapiternext", fl.tl.voidT, true, true, nil, iterPtr)
		return nil
	}

	// Stage 2 GoIR emits OpMapIterInit once before the loop and OpMapIterNext at
	// the loop header. Since runtime.mapiterinit already positions maps.Iter on
	// entry 0, skip runtime.mapiternext on the first iteration (started == 0)
	// and call runtime.mapiternext(iterPtr) on every subsequent iteration.
	flagPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.mapIterStructSize(), "iter.started", iterPtr)
	started := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i8T, 1, "", flagPtr)
	zero8 := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
	isStarted := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", started, zero8)

	bAdvance := fl.lirFn.AddBlock()
	bFirst := fl.lirFn.AddBlock()
	bCheck := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{isStarted}, []ssa.BlockID{bAdvance, bFirst})

	nextCall := fl.lirFn.AddValue(bAdvance, lir.OpCall, fl.tl.voidT, int64(lir.CCGo), "runtime.mapiternext", iterPtr)
	fl.setValDebug(nextCall, v)
	fl.lirFn.Value(nextCall).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(nextCall, nil)
	fl.lirFn.SetBlock(bAdvance, lir.BlockPlain, nil, []ssa.BlockID{bCheck})

	one8 := fl.lirFn.AddValue(bFirst, lir.OpConstInt, fl.tl.i8T, 1, "")
	_ = fl.lirFn.AddValue(bFirst, lir.OpStore, fl.tl.voidT, 1, "", flagPtr, one8)
	fl.lirFn.SetBlock(bFirst, lir.BlockPlain, nil, []ssa.BlockID{bCheck})

	// maps.Iter guarantees key pointer at offset 0 (nil on end) and elem pointer at offset wordSize.
	keyPtr := fl.lirFn.AddValue(bCheck, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", iterPtr)
	nullPtr := fl.lirFn.AddValue(bCheck, lir.OpConstNull, fl.tl.ptrT, 0, "")
	okVal := fl.lirFn.AddValue(bCheck, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", keyPtr, nullPtr)
	if len(resTypes) == 1 {
		fl.curBlk = bCheck
		fl.bindSingleOrTuple(v, okVal)
		return nil
	}

	bHit := fl.lirFn.AddBlock()
	bMiss := fl.lirFn.AddBlock()
	bJoin := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bCheck, lir.BlockIf, []ssa.ValueID{okVal}, []ssa.BlockID{bHit, bMiss})

	slots := fl.preMapSlots[v.ID()]
	hitVals := make([]ssa.ValueID, len(resTypes))
	missVals := make([]ssa.ValueID, len(resTypes))

	// Load key (index 1) and optional elem (index 2) only when keyPtr != nil.
	fl.registerBaseOf(keyPtr, iterPtr)
	keyT := resTypes[1]
	var err error
	if hitVals[1], err = fl.loadMapSlotValue(bHit, keyPtr, keyT, slots.iterKey, v); err != nil {
		return err
	}
	if missVals[1], err = fl.zeroMapSlotValue(bMiss, keyT, slots.iterKey, v); err != nil {
		return err
	}
	if len(resTypes) >= 3 {
		valT := resTypes[2]
		elemField := fl.lirFn.AddValue(bHit, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "iter.elem", iterPtr)
		elemPtr := fl.lirFn.AddValue(bHit, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", elemField)
		fl.registerBaseOf(elemPtr, iterPtr)
		if hitVals[2], err = fl.loadMapSlotValue(bHit, elemPtr, valT, slots.iterVal, v); err != nil {
			return err
		}
		if missVals[2], err = fl.zeroMapSlotValue(bMiss, valT, slots.iterVal, v); err != nil {
			return err
		}
	}

	// Link bHit before bMiss so bJoin predecessors are strictly [bHit, bMiss].
	fl.lirFn.SetBlock(bHit, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	fl.lirFn.SetBlock(bMiss, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	out := make([]ssa.ValueID, len(resTypes))
	out[0] = okVal
	for i := 1; i < len(resTypes); i++ {
		rt := resTypes[i]
		if isLargeAggregate(rt) {
			if hitVals[i] == missVals[i] {
				out[i] = hitVals[i] // Dominating entry-block stack slot written in both branches.
			} else {
				phi := fl.lirFn.AddValue(bJoin, lir.OpPhi, fl.tl.ptrT, 0, "", hitVals[i], missVals[i])
				fl.meta.rootInput.GCRoots[phi] = true
				out[i] = phi
			}
			continue
		}
		physT, err := fl.tl.lowerSSAType(rt.ID())
		if err != nil {
			return err
		}
		phi := fl.lirFn.AddValue(bJoin, lir.OpPhi, physT, 0, "", hitVals[i], missVals[i])
		if rt.HasPointers() {
			fl.registerGCRoot(phi, rt.ID())
		}
		out[i] = phi
	}

	fl.curBlk = bJoin
	fl.tupleResults[v.ID()] = out
	return nil
}

// isReadOnlyMapsLookupSym reports whether sym is a read-only internal/runtime/maps
// lookup helper that never allocates or resumes after a GC safepoint (panicking
// key-hash/key-equal paths unwind strictly out without resuming the lookup frame).
func isReadOnlyMapsLookupSym(sym string) bool {
	if rtcontract.IsNoAllocMapsLookupSym(sym) {
		return true
	}
	switch sym {
	case "runtime.mapaccess1",
		"runtime.mapaccess2",
		"(*internal/runtime/maps.Map).getWithKey",
		"(*internal/runtime/maps.Map).getWithKeySmall",
		"(*internal/runtime/maps.Map).getWithoutKey",
		"(*internal/runtime/maps.Map).getWithoutKeySmall",
		"(*internal/runtime/maps.table).getWithKey",
		"(*internal/runtime/maps.table).getWithoutKey":
		return true
	}
	return false
}

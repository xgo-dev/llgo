package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// collectTransientResumeRetSlots identifies OpAlloc values in a $resume entry
// block (or a single-body coroutine's dispatch block) that serve exclusively as
// transient child-resume retSlots whose values are loaded immediately after
// non-safepoint runtime.coroFreeFrame and never escape or survive across any
// safepoint. Skipping ShadowFrame.Ranges for these slots avoids N entry
// memsets, N range descriptors, and enables dynamic NSlots packing.
func collectTransientResumeRetSlots(pkg *goir.Package, fn goir.Func, rpo []ssa.BlockID) map[ssa.ValueID]bool {
	if fn.NumBlocks() == 0 {
		return nil
	}
	isResume := isCoroResumeFunc(pkg, fn)
	requireDirectCall := false
	var scanBlk goir.Block
	if isResume {
		scanBlk = fn.BlockAt(0)
	} else if pkg != nil {
		if _, hasMeta := pkg.CoroFrameMeta(fn.Sym()); hasMeta {
			b0 := fn.BlockAt(0)
			if b0.Kind() == goir.BlockIf && b0.NumSuccs() == 2 {
				scanBlk = fn.Block(b0.Succ(0))
				requireDirectCall = true
			}
		}
	}
	if !scanBlk.Valid() {
		return nil
	}
	// Map OpAlloc tuple ID -> its data projection OpSelectN(0) ID.
	allocToPtr := make(map[ssa.ValueID]ssa.ValueID)
	ptrToAlloc := make(map[ssa.ValueID]ssa.ValueID)
	for vi := range scanBlk.NumValues() {
		v := scanBlk.Value(vi)
		if v.Op() == goir.OpAlloc {
			allocToPtr[v.ID()] = ssa.NoValue
		} else if v.Op() == goir.OpSelectN && v.AuxInt() == 0 && v.NumArgs() > 0 {
			src := v.ArgID(0)
			if _, ok := allocToPtr[src]; ok {
				allocToPtr[src] = v.ID()
				ptrToAlloc[v.ID()] = src
			}
		}
	}
	if len(ptrToAlloc) == 0 {
		return nil
	}
	// Map derived values (OpConvert / OpFieldAddr / OpPhi) back to their root OpAlloc(s).
	valOwners := make(map[ssa.ValueID][]ssa.ValueID, len(ptrToAlloc)*2)
	for ptrID, allocID := range ptrToAlloc {
		valOwners[ptrID] = []ssa.ValueID{allocID}
	}
	appendOwners := func(dst ssa.ValueID, src []ssa.ValueID) {
		cur := valOwners[dst]
		for _, o := range src {
			dup := false
			for _, existing := range cur {
				if existing == o {
					dup = true
					break
				}
			}
			if !dup {
				cur = append(cur, o)
			}
		}
		valOwners[dst] = cur
	}
	disqualified := make(map[ssa.ValueID]bool)
	sawDirectCallUse := make(map[ssa.ValueID]bool)
	for _, bid := range rpo {
		gb := fn.BlockAt(int(bid))
		seenSafepoint := false
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			op := v.Op()
			// Check if any operand derives from candidate OpAlloc(s).
			for ai := range v.NumArgs() {
				owners := valOwners[v.ArgID(ai)]
				if len(owners) == 0 {
					continue
				}
				switch op {
				case goir.OpConvert, goir.OpFieldAddr:
					if ai == 0 {
						appendOwners(v.ID(), owners)
					} else {
						for _, owner := range owners {
							disqualified[owner] = true
						}
					}
				case goir.OpPhi:
					if !v.IsMemory() {
						appendOwners(v.ID(), owners)
					} else {
						for _, owner := range owners {
							disqualified[owner] = true
						}
					}
				case goir.OpCallIndirect:
					if !v.HasFlag(goir.FlagDirectCall) {
						for _, owner := range owners {
							disqualified[owner] = true
						}
					} else {
						for _, owner := range owners {
							sawDirectCallUse[owner] = true
						}
					}
				case goir.OpLoad:
					if seenSafepoint {
						for _, owner := range owners {
							disqualified[owner] = true
						}
					}
				case goir.OpMemZero:
					if ai != 0 {
						for _, owner := range owners {
							disqualified[owner] = true
						}
					}
				default:
					for _, owner := range owners {
						disqualified[owner] = true
					}
				}
			}
			// Track whether any instruction before subsequent loads in this block
			// could act as a safepoint.
			switch op {
			case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
				goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
				goir.OpSelectN, goir.OpFieldAddr, goir.OpConvert, goir.OpLoad, goir.OpStore,
				goir.OpMemZero, goir.OpPhi, goir.OpParam, goir.OpAlloc:
			case goir.OpCall:
				if v.SymName() != "runtime.coroFreeFrame" && v.SymName() != "runtime.rtFreeCoroChain" {
					seenSafepoint = true
				}
			default:
				seenSafepoint = true
			}
		}
		for ci := range gb.NumControls() {
			for _, owner := range valOwners[gb.Control(ci)] {
				disqualified[owner] = true
			}
		}
	}
	out := make(map[ssa.ValueID]bool, len(ptrToAlloc))
	for allocID, ptrID := range allocToPtr {
		if ptrID != ssa.NoValue && !disqualified[allocID] && (!requireDirectCall || sawDirectCallUse[allocID]) {
			out[allocID] = true
		}
	}
	return out
}

// maxStackSlotBytes caps entry-block OpStackAlloc sizes so giant aggregates
// (e.g. [128<<20]byte in nilptr2.go) do not overflow fixed OS thread stacks
// in the function prologue before reaching runtime nil/bounds checks.
const maxStackSlotBytes int64 = 64 << 10

func (fl *funcLowerer) scanAndAllocEntrySlots(b0 ssa.BlockID, rpo []ssa.BlockID) error {
	allocSlot := func(size, align int64, name string) ssa.ValueID {
		if size <= 0 {
			size = 1
		}
		id := fl.lirFn.AddValue(b0, lir.OpStackAlloc, fl.tl.ptrT, size, name)
		if align > fl.tl.wordSize {
			fl.lirFn.Value(id).AddFlags(lir.EncodeAlignFlag(align))
		}
		fl.stackAllocSet[id] = true
		fl.noWBSet[id] = true
		return id
	}

	var sharedSRet ssa.ValueID
	var maxSharedSRet int64
	var maxSharedSRetAlign int64
	var sharedBox ssa.ValueID
	var maxSharedBox int64
	var maxSharedBoxAlign int64
	var sharedWord ssa.ValueID
	var sharedCmp [2]ssa.ValueID
	var maxSharedCmp int64
	var maxSharedCmpAlign int64

	transientRetSlots := collectTransientResumeRetSlots(fl.pl.pkg, fl.goFn, rpo)
	fl.transientRetSlots = transientRetSlots
	coalescedAggLoad := fl.planSingleBodyAggSlotCoalesce(rpo)
	var deferredAggLoads []goir.Value

	for _, bid := range rpo {
		gb := fl.goFn.BlockAt(int(bid))
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpDeferPush:
				if err := fl.recordDeferEntry(v, allocSlot); err != nil {
					return err
				}
			case goir.OpAlloc:
				allocT := fl.allocElemType(v)
				if allocT.Size() > 0 && allocT.Size() <= maxStackSlotBytes {
					slot := allocSlot(allocT.Size(), allocT.Align(), fmt.Sprintf("local_%d", v.ID()))
					fl.preAllocSlot[v.ID()] = slot
					if !transientRetSlots[v.ID()] {
						fl.registerStackRange(slot, 0, allocT)
					}
				}
			case goir.OpLoad, goir.OpConstZero, goir.OpUndef:
				resTypes := fl.dataResultTypes(v)
				if len(resTypes) == 1 && isLargeAggregate(resTypes[0]) && resTypes[0].Size() <= maxStackSlotBytes {
					if v.Op() == goir.OpLoad && coalescedAggLoad[v.ID()] != ssa.NoValue {
						deferredAggLoads = append(deferredAggLoads, v)
						continue
					}
					slot := allocSlot(resTypes[0].Size(), resTypes[0].Align(), fmt.Sprintf("agg_%d", v.ID()))
					fl.preAllocSlot[v.ID()] = slot
					fl.registerStackRange(slot, 0, resTypes[0])
				}
			case goir.OpTypeAssert:
				resTypes := fl.dataResultTypes(v)
				if len(resTypes) >= 1 && isLargeAggregate(resTypes[0]) && resTypes[0].Size() <= maxStackSlotBytes {
					slot := allocSlot(max(resTypes[0].Size(), 1), resTypes[0].Align(), fmt.Sprintf("assert_%d", v.ID()))
					fl.preAllocSlot[v.ID()] = slot
					fl.registerStackRange(slot, 0, resTypes[0])
				}
			case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall:
				isC, isIndirect, rawSym, _, _, _ := fl.resolveCCallSite(v)
				if isC && !v.HasFlag(goir.FlagNonBlock) && (isIndirect || !directive.IsAllowlistedNonBlockingC(stripCPrefix(rawSym))) && !(fl.pl.opts.Target != nil && fl.pl.opts.Target.IsFreestanding()) && !fl.pl.canElideCCallState() {
					fl.hasBlockingC = true
				}
				resTypes := fl.dataResultTypes(v)
				if len(resTypes) > 0 {
					ls, err := fl.tl.lowerCallSig(nil, resTypes, directive.CallConvGo, false)
					if err != nil {
						return err
					}
					if ls.hasSRet {
						hasLargeRet := false
						for _, rt := range resTypes {
							if isLargeAggregate(rt) {
								hasLargeRet = true
								break
							}
						}
						if hasLargeRet {
							if ls.sretSize <= maxStackSlotBytes {
								sretSlot := allocSlot(ls.sretSize, 0, fmt.Sprintf("sret_%d", v.ID()))
								if ls.sretAlign > 1 {
									fl.lirFn.Value(sretSlot).AddFlags(lir.EncodeAlignFlag(ls.sretAlign))
								}
								fl.preSRetSlot[v.ID()] = sretSlot
								for ri, rt := range resTypes {
									if isLargeAggregate(rt) {
										fl.registerStackRange(sretSlot, ls.sretResultOffset[ri], rt)
									}
								}
							}
						} else {
							if sharedSRet == ssa.NoValue {
								sharedSRet = allocSlot(ls.sretSize, 0, "sret_shared")
								maxSharedSRet = ls.sretSize
								maxSharedSRetAlign = ls.sretAlign
							} else {
								if ls.sretSize > maxSharedSRet {
									maxSharedSRet = ls.sretSize
								}
								if ls.sretAlign > maxSharedSRetAlign {
									maxSharedSRetAlign = ls.sretAlign
								}
							}
							fl.preSRetSlot[v.ID()] = sharedSRet
						}
					}
				}
			case goir.OpChanSend, goir.OpChanRecv:
				fl.allocChanEntrySlot(v, allocSlot)
			case goir.OpCmpEQ, goir.OpCmpNE:
				if v.NumArgs() >= 2 {
					at := v.Arg(0).Type()
					if (at.Kind() == goir.TypeArray || at.Kind() == goir.TypeStruct) && at.Size() > 0 && !isLargeAggregate(at) {
						if sharedCmp[0] == ssa.NoValue {
							sharedCmp[0] = allocSlot(at.Size(), 0, "cmpx_shared")
							sharedCmp[1] = allocSlot(at.Size(), 0, "cmpy_shared")
							maxSharedCmp = at.Size()
							maxSharedCmpAlign = at.Align()
						} else {
							if at.Size() > maxSharedCmp {
								maxSharedCmp = at.Size()
							}
							if at.Align() > maxSharedCmpAlign {
								maxSharedCmpAlign = at.Align()
							}
						}
						fl.preCmpSlot[v.ID()] = sharedCmp
					}
				}
			case goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete, goir.OpMapIterInit, goir.OpMapIterNext:
				fl.allocMapEntrySlots(v, allocSlot)
			case goir.OpMakeIface:
				if v.NumArgs() >= 1 && !(v.HasFlag(goir.FlagDStackSlot) && v.NumArgs() == 2) {
					dt := fl.pl.pkg.Type(v.AuxType())
					if v.AuxType() == 0 {
						dt = v.Arg(0).Type()
					}
					if dt.Valid() && dt.Kind() != goir.TypeInterface && dt.Size() > 0 && !goir.IsDirectIface(dt) && !goir.IsStaticBoxedConcreteMakeIface(v) {
						if isLargeAggregate(dt) {
							if v.HasFlag(goir.FlagDStack) && dt.Size() <= maxStackSlotBytes {
								slot := allocSlot(max(dt.Size(), 1), dt.Align(), fmt.Sprintf("box_%d", v.ID()))
								fl.preBoxSlot[v.ID()] = slot
								fl.registerStackRange(slot, 0, dt)
							}
						} else if v.HasFlag(goir.FlagDStack) {
							slot := allocSlot(max(dt.Size(), 1), dt.Align(), fmt.Sprintf("box_%d", v.ID()))
							fl.preBoxSlot[v.ID()] = slot
							fl.registerStackRange(slot, 0, dt)
						} else {
							sz := max(dt.Size(), 1)
							if sharedBox == ssa.NoValue {
								sharedBox = allocSlot(sz, 0, "box_shared")
								maxSharedBox = sz
								maxSharedBoxAlign = dt.Align()
							} else {
								if sz > maxSharedBox {
									maxSharedBox = sz
								}
								if dt.Align() > maxSharedBoxAlign {
									maxSharedBoxAlign = dt.Align()
								}
							}
							fl.preBoxSlot[v.ID()] = sharedBox
						}
					}
				}
			case goir.OpSliceMake:
				fl.tryAllocStackSliceSlot(v, allocSlot)
			case goir.OpMakeClosure:
				if !goir.IsZeroAllocClosure(v) && v.HasFlag(goir.FlagDStack) {
					envAlign := int64(1)
					for i := range v.NumArgs() {
						if a := max(v.Arg(i).Type().Align(), 1); a > envAlign {
							envAlign = a
						}
					}
					off := alignUp(fl.tl.wordSize, envAlign)
					fieldOffs := make([]int64, v.NumArgs())
					for i := range v.NumArgs() {
						ft := v.Arg(i).Type()
						off = alignUp(off, max(ft.Align(), 1))
						fieldOffs[i] = off
						off += ft.Size()
					}
					totalSz := alignUp(off, max(fl.tl.wordSize, envAlign))
					if totalSz > 0 && totalSz <= 4096 {
						slot := allocSlot(totalSz, envAlign, fmt.Sprintf("clo_%d", v.ID()))
						fl.preAllocSlot[v.ID()] = slot
						for i := range v.NumArgs() {
							fl.registerStackRange(slot, fieldOffs[i], v.Arg(i).Type())
						}
					}
				}
			case goir.OpSliceAppend:
				if sharedWord == ssa.NoValue {
					sharedWord = allocSlot(fl.tl.wordSize, 0, "word_shared")
				}
				fl.preWordSlot[v.ID()] = sharedWord
			case goir.OpIntrinsic:
				if v.SymName() == "runtime.decoderune" {
					if sharedWord == ssa.NoValue {
						sharedWord = allocSlot(fl.tl.wordSize, 0, "word_shared")
					}
					fl.preWordSlot[v.ID()] = sharedWord
				}
			case goir.OpConvert:
				if v.NumArgs() >= 1 {
					srcT := v.Arg(0).Type()
					dstT := v.Type()
					if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
						dstT = resTypes[0]
					}
					sk, dk := srcT.Kind(), dstT.Kind()
					needOutLen := (isIntTypeKind(sk) && dk == goir.TypeString) ||
						(sk == goir.TypeString && dk == goir.TypeSlice && dstT.Elem().Kind() == goir.TypeInt32) ||
						(sk == goir.TypeSlice && srcT.Elem().Kind() == goir.TypeInt32 && dk == goir.TypeString)
					if needOutLen {
						if sharedWord == ssa.NoValue {
							sharedWord = allocSlot(fl.tl.wordSize, 0, "word_shared")
						}
						fl.preWordSlot[v.ID()] = sharedWord
					}
					if sk == goir.TypeSlice && dk == goir.TypeArray && isLargeAggregate(dstT) && dstT.Size() <= maxStackSlotBytes {
						slot := allocSlot(max(dstT.Size(), 1), dstT.Align(), fmt.Sprintf("s2a_%d", v.ID()))
						fl.preBoxSlot[v.ID()] = slot
						fl.registerStackRange(slot, 0, dstT)
					}
					if v.HasFlag(goir.FlagStackBuf) {
						if sk == goir.TypeString && dk == goir.TypeSlice && dstT.Elem().Kind() == goir.TypeUint8 {
							if v.Arg(0).Op() == goir.OpConstString {
								if n := int64(len(v.Arg(0).SymName())); n > 0 && n <= goir.MaxStackConstStringBytes {
									fl.preAllocSlot[v.ID()] = allocSlot(n, 0, fmt.Sprintf("str2b_%d", v.ID()))
								}
							} else {
								fl.preAllocSlot[v.ID()] = allocSlot(goir.StackTmpBufBytes, 0, fmt.Sprintf("str2b_%d", v.ID()))
							}
						} else if sk == goir.TypeSlice && srcT.Elem().Kind() == goir.TypeUint8 && dk == goir.TypeString {
							fl.preAllocSlot[v.ID()] = allocSlot(goir.StackTmpBufBytes, 0, fmt.Sprintf("b2str_%d", v.ID()))
						}
					}
				}
			}
		}
	}

	fl.finishSingleBodyAggSlotCoalesce(deferredAggLoads, coalescedAggLoad, allocSlot)

	if sharedSRet != ssa.NoValue && maxSharedSRet > 0 {
		fl.lirFn.SetValueAuxInt(sharedSRet, maxSharedSRet)
		if maxSharedSRetAlign > 1 {
			fl.lirFn.AddValueFlags(sharedSRet, lir.EncodeAlignFlag(maxSharedSRetAlign))
		}
	}
	if sharedBox != ssa.NoValue && maxSharedBox > 0 {
		fl.lirFn.SetValueAuxInt(sharedBox, maxSharedBox)
		if maxSharedBoxAlign > fl.tl.wordSize {
			fl.lirFn.AddValueFlags(sharedBox, lir.EncodeAlignFlag(maxSharedBoxAlign))
		}
	}
	if sharedCmp[0] != ssa.NoValue && maxSharedCmp > 0 {
		fl.lirFn.SetValueAuxInt(sharedCmp[0], maxSharedCmp)
		fl.lirFn.SetValueAuxInt(sharedCmp[1], maxSharedCmp)
		if maxSharedCmpAlign > fl.tl.wordSize {
			fl.lirFn.AddValueFlags(sharedCmp[0], lir.EncodeAlignFlag(maxSharedCmpAlign))
			fl.lirFn.AddValueFlags(sharedCmp[1], lir.EncodeAlignFlag(maxSharedCmpAlign))
		}
	}

	if fl.hasDefer {
		fl.deferMask = allocSlot(8, 0, "defer_mask")
		fl.ehSlot = allocSlot(ehSlotSizeForTarget(fl.pl.opts.Target, fl.tl.wordSize, fl.tl.addrSize), 0, "eh_slot")
		if fl.useDynamicDefer() {
			fl.registerRawStackRange(fl.deferMask, 0, fl.pl.internSinglePtrRTTI())
		} else {
			for i := range fl.defers {
				for ai, at := range fl.defers[i].argTypes {
					if at.Size() > maxStackSlotBytes {
						slot := allocSlot(fl.tl.addrSize, 0, fmt.Sprintf("defer_%d_arg%d_ptr", i, ai))
						fl.defers[i].argSlots[ai] = slot
						fl.registerRawStackRange(slot, 0, fl.pl.internSinglePtrRTTI())
						continue
					}
					slot := allocSlot(max(at.Size(), 1), at.Align(), fmt.Sprintf("defer_%d_arg%d", i, ai))
					fl.defers[i].argSlots[ai] = slot
					fl.registerStackRange(slot, 0, at)
				}
			}
		}
	}
	if fl.hasBlockingC && fl.pl.opts.GCCaps.NeedsShadowRoots {
		fl.exRootSlot = allocSlot(fl.tl.shadowHeaderSize()+fl.tl.wordSize, 0, "ex_root_slot")
	}
	fl.computeNoInBounds(rpo)
	return nil
}

// isUnmanagedCoroPtrLoad reports whether GoIR OpLoad v strictly loads an
// unmanaged coroutine frame pointer (disjoint from the Go GC heap, matching
// verify/lean/CoroRootChain.lean):
//  1. frame.Child (field 0 at CoroFrameABI.ChildOffset == 0) of param p1 in
//     $resume or $resumeUnwind; or
//  2. tls.suspFrame (field 1 of *runtime.tlsState derived from p0 in $resume
//     or runtime.tlsPtr() in a Stage 5 lowered coroutine function).
func (fl *funcLowerer) isUnmanagedCoroPtrLoad(v goir.Value) bool {
	if v.Op() != goir.OpLoad || v.NumArgs() == 0 {
		return false
	}
	addr := v.Arg(0)
	if addr.Op() != goir.OpFieldAddr || addr.NumArgs() == 0 {
		return false
	}
	base := addr.Arg(0)
	origBase := base
	for base.Op() == goir.OpConvert && base.NumArgs() > 0 {
		base = base.Arg(0)
	}

	// Case 1: frame.Child at offset CoroFrameABI.ChildOffset (0) of param 1 in
	// $resume/$resumeUnwind, or of *pkg.F$frame in a single-body coroutine.
	isSingleBodyFrame := false
	if !fl.isResumeFn && !fl.isResumeUnwindFn && isCoroFramePtrType(origBase.Type()) {
		_, isSingleBodyFrame = fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym())
	}
	if (((fl.isResumeFn || fl.isResumeUnwindFn) && fl.resumeFrmGoParam != ssa.NoValue &&
		base.ID() == fl.resumeFrmGoParam) || isSingleBodyFrame) && addr.AuxInt() == 0 {
		if origT := origBase.Type(); origT.Kind() == goir.TypePointer {
			if elem := origT.Elem(); elem.Kind() == goir.TypeStruct && elem.NumFields() > 0 {
				abi := gc.CoroFrameABIForTarget(fl.tl.wordSize, fl.tl.addrSize)
				if elem.Field(0).Offset == abi.ChildOffset {
					return true
				}
			}
		}
	}

	// Case 2: tls.suspFrame (field 1 of *runtime.tlsState) in $resume or Stage 5 coro entry.
	if addr.AuxInt() == 1 {
		if origT := origBase.Type(); origT.Kind() == goir.TypePointer && origT.Elem().Name() == "runtime.tlsState" {
			if fl.isResumeFn && fl.resumeTLSGoParam != ssa.NoValue && base.ID() == fl.resumeTLSGoParam {
				return true
			}
			if _, hasMeta := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym()); hasMeta {
				if base.Op() == goir.OpSelectN && base.AuxInt() == 0 && base.NumArgs() > 0 {
					call := base.Arg(0)
					if call.Op() == goir.OpCall && call.SymName() == "runtime.tlsPtr" {
						return true
					}
				}
			}
		}
	}
	return false
}

func (fl *funcLowerer) lowerCoroAllocFrame(v goir.Value) {
	sz := v.AuxInt()
	if sz <= 0 {
		sz = gc.CoroFrameABIForTarget(fl.tl.wordSize, fl.tl.addrSize).HeaderSize
	}
	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, sz, "")
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.coroAllocFrame", szVal)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	fl.noWBSet[callID] = true
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 {
		fl.registerGCRoot(callID, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, callID)
}

func (fl *funcLowerer) lowerCoroSuspend(v goir.Value) {
	// Stage 5 coro lowering already writes frame.State and tls.suspFrame
	// explicitly before emitting OpCoroSuspend (setting tls.suspFrame=frame
	// in initial pkg.F and preserving tls.suspFrame=nil in pkg.F$resume),
	// so OpCoroSuspend is a zero-cost marker for lowered coroutine pairs.
	if fl.isResumeFn {
		return
	}
	if _, hasMeta := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym()); hasMeta {
		return
	}
	stateVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, v.AuxInt(), "")
	args := make([]ssa.ValueID, 0, 1+v.NumArgs())
	args = append(args, stateVal)
	args = append(args, fl.resolveArgs(v)...)
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.coroSuspend", args...)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
}

// canMarkInBounds reports whether a GEP derived from goVal may soundly carry
// LLVM `inbounds`. Values derived from OpConvert int->ptr (uintptr round-trip)
// or OpPtrAdd (unsafe.Add, which may produce negative or out-of-object offsets)
// return false. Globals and string constants are emitted with their exact size
// or as unsized `external global [0 x i8]` across modules/shards, so bounds-
// checked Go accesses on them remain safe for `inbounds`.
func (fl *funcLowerer) canMarkInBounds(goVal ssa.ValueID) bool {
	if fl.goNoInBounds == nil || int(goVal) < 0 || int(goVal) >= len(fl.goNoInBounds) {
		return true
	}
	return !fl.goNoInBounds[goVal]
}

func (fl *funcLowerer) computeNoInBounds(rpo []ssa.BlockID) {
	nVals := fl.goFn.NumValues()
	if nVals == 0 {
		return
	}
	var tainted []bool
	mark := func(id ssa.ValueID) bool {
		if tainted == nil {
			tainted = make([]bool, nVals)
		}
		if tainted[id] {
			return false
		}
		tainted[id] = true
		return true
	}
	// Seed values whose pointer provenance cannot safely support LLVM inbounds.
	for _, bid := range rpo {
		gb := fl.goFn.BlockAt(int(bid))
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpPtrAdd:
				mark(v.ID())
			case goir.OpConvert:
				if v.NumArgs() >= 1 {
					sk := v.Arg(0).Type().Kind()
					dk := v.Type().Kind()
					if isIntTypeKind(sk) && (dk == goir.TypePointer || dk == goir.TypeUnsafePtr) {
						mark(v.ID())
					}
				}
			}
		}
	}
	if tainted == nil {
		return
	}
	// Propagate taint through pointer/slice/string-carrying SSA ops to a fixed point.
	changed := true
	for changed {
		changed = false
		for _, bid := range rpo {
			gb := fl.goFn.BlockAt(int(bid))
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				if tainted[v.ID()] {
					continue
				}
				switch v.Op() {
				case goir.OpPhi:
					for ai := range v.NumArgs() {
						if tainted[v.ArgID(ai)] {
							changed = mark(v.ID()) || changed
							break
						}
					}
				case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpSliceSub,
					goir.OpSlicePtr, goir.OpStringPtr, goir.OpSelectN:
					if v.NumArgs() >= 1 && tainted[v.ArgID(0)] {
						changed = mark(v.ID()) || changed
					}
				case goir.OpSliceMake:
					if v.NumArgs() == 3 && tainted[v.ArgID(0)] {
						changed = mark(v.ID()) || changed
					}
				case goir.OpSliceAppend:
					if v.NumArgs() >= 1 && tainted[v.ArgID(0)] {
						changed = mark(v.ID()) || changed
					}
				case goir.OpConvert:
					if v.NumArgs() >= 1 && tainted[v.ArgID(0)] {
						sk := v.Arg(0).Type().Kind()
						dk := v.Type().Kind()
						if (sk == goir.TypePointer || sk == goir.TypeUnsafePtr || sk == goir.TypeSlice || sk == goir.TypeString) &&
							(dk == goir.TypePointer || dk == goir.TypeUnsafePtr || dk == goir.TypeSlice || dk == goir.TypeString) {
							changed = mark(v.ID()) || changed
						}
					}
				case goir.OpIntrinsic:
					switch v.SymName() {
					case "unsafe.Slice", "unsafe.String":
						if v.NumArgs() >= 1 && tainted[v.ArgID(0)] {
							changed = mark(v.ID()) || changed
						}
					}
				}
			}
		}
	}
	fl.goNoInBounds = tainted
}

// emitHeapTempAlloc allocates a zeroed GC-managed buffer for an oversized
// aggregate (> maxStackSlotBytes) at the point of use rather than on the stack.
func (fl *funcLowerer) emitHeapTempAlloc(blk ssa.BlockID, elemT goir.Type, src goir.Value) ssa.ValueID {
	if elemT.Valid() && elemT.IsNotInHeap() {
		fl.recordErr(fl.notInHeapAllocErr(elemT))
		return fl.lirFn.AddValue(blk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	}
	szVal := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.wordT, max(elemT.Size(), 1), "")
	var callID ssa.ValueID
	if !elemT.HasPointers() {
		callID = fl.lirFn.AddValue(blk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
	} else {
		rttiSym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), elemT)
		if !fl.pl.seenGlobals[rttiSym] {
			rttiSym = fl.pl.internTypeGCRTTI(elemT)
		}
		rttiPtr := fl.lirFn.AddValue(blk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
		callID = fl.lirFn.AddValue(blk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
	}
	fl.setValDebug(callID, src)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(callID, nil)
	fl.meta.rootInput.GCRoots[callID] = true
	return callID
}

// resolveSRetSlot returns the preallocated stack sret slot for v or allocates
// a GC-managed heap buffer when the sret return frame exceeds maxStackSlotBytes.
func (fl *funcLowerer) resolveSRetSlot(v goir.Value, ls loweredSig) ssa.ValueID {
	if slot := fl.preSRetSlot[v.ID()]; slot != ssa.NoValue {
		return slot
	}
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) == 1 {
		return fl.emitHeapTempAlloc(fl.curBlk, resTypes[0], v)
	}
	for _, rt := range resTypes {
		if rt.Valid() && rt.IsNotInHeap() {
			fl.recordErr(fl.notInHeapAllocErr(rt))
			return fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		}
	}
	rttiSym := fl.pl.internMultiSRetRTTI(resTypes, ls.sretResultOffset, ls.sretSize)
	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, max(ls.sretSize, 1), "")
	var callID ssa.ValueID
	if rttiSym == "" {
		callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
	} else {
		rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
		callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
	}
	fl.setValDebug(callID, v)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(callID, nil)
	fl.meta.rootInput.GCRoots[callID] = true
	return callID
}

// emitNilCheckPtr guards ptr against nil, invoking runtime.checkNil on the trap
// path (wrapped in BlockInvoke when fl.hasDefer so defers/recover unwind cleanly).
func (fl *funcLowerer) emitNilCheckPtr(ptr ssa.ValueID, src goir.Value) {
	if fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit() {
		return
	}
	nilPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	isNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", ptr, nilPtr)
	fl.lirFn.Value(isNil).AddFlags(lir.FlagUnlikely)
	bTrap := fl.lirFn.AddBlock()
	bOK := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bTrap, bOK})
	pCall := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkNil", nilPtr)
	fl.finishPanicBlock(bTrap, pCall, src)
	fl.curBlk = bOK
}

package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// collectTransientResumeRetSlots identifies b0 OpAlloc values in a $resume
// function that serve exclusively as transient child-resume retSlots whose
// values are loaded immediately after non-safepoint runtime.coroFreeFrame and
// never escape or survive across any safepoint. Skipping ShadowFrame.Ranges
// for these slots avoids N entry memsets, N range descriptors, and enables
// dynamic NSlots packing.
func collectTransientResumeRetSlots(fn goir.Func, rpo []ssa.BlockID) map[ssa.ValueID]bool {
	if !strings.HasSuffix(fn.Sym(), "$resume") || fn.NumBlocks() == 0 {
		return nil
	}
	b0 := fn.BlockAt(0)
	// Map OpAlloc tuple ID -> its data projection OpSelectN(0) ID.
	allocToPtr := make(map[ssa.ValueID]ssa.ValueID)
	ptrToAlloc := make(map[ssa.ValueID]ssa.ValueID)
	for vi := range b0.NumValues() {
		v := b0.Value(vi)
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
	// Map derived values (OpConvert / OpFieldAddr / OpPhi) back to their root b0 OpAlloc(s).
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
	for _, bid := range rpo {
		gb := fn.BlockAt(int(bid))
		seenSafepoint := false
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			op := v.Op()
			// Check if any operand derives from candidate b0 OpAlloc(s).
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
				if v.SymName() != "runtime.coroFreeFrame" {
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
		if ptrID != ssa.NoValue && !disqualified[allocID] {
			out[allocID] = true
		}
	}
	return out
}

func (fl *funcLowerer) scanAndAllocEntrySlots(b0 ssa.BlockID, rpo []ssa.BlockID) error {
	allocSlot := func(size int64, name string) ssa.ValueID {
		if size <= 0 {
			size = 1
		}
		id := fl.lirFn.AddValue(b0, lir.OpStackAlloc, fl.tl.ptrT, size, name)
		fl.stackAllocSet[id] = true
		fl.noWBSet[id] = true
		return id
	}

	var sharedSRet ssa.ValueID
	var maxSharedSRet int64
	var maxSharedSRetAlign int64
	var sharedBox ssa.ValueID
	var maxSharedBox int64
	var sharedWord ssa.ValueID
	var sharedCmp [2]ssa.ValueID
	var maxSharedCmp int64

	transientRetSlots := collectTransientResumeRetSlots(fl.goFn, rpo)

	for _, bid := range rpo {
		gb := fl.goFn.BlockAt(int(bid))
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpDeferPush:
				fl.hasDefer = true
				idx := len(fl.defers)
				argTypes := make([]goir.Type, v.NumArgs())
				for i := range argTypes {
					argTypes[i] = v.Arg(i).Type()
				}
				fl.defers = append(fl.defers, deferEntry{
					bit:      uint(idx),
					sym:      v.SymName(),
					argTypes: argTypes,
					argSlots: make([]ssa.ValueID, len(argTypes)),
				})
				fl.deferByGoIRVal[v.ID()] = idx
			case goir.OpAlloc:
				allocT := fl.allocElemType(v)
				slot := allocSlot(max(allocT.Size(), 1), fmt.Sprintf("local_%d", v.ID()))
				fl.preAllocSlot[v.ID()] = slot
				if isLargeAggregate(allocT) || !transientRetSlots[v.ID()] {
					fl.registerStackRange(slot, 0, allocT)
				}
			case goir.OpLoad, goir.OpConstZero, goir.OpUndef:
				resTypes := fl.dataResultTypes(v)
				if len(resTypes) == 1 && isLargeAggregate(resTypes[0]) {
					slot := allocSlot(resTypes[0].Size(), fmt.Sprintf("agg_%d", v.ID()))
					fl.preAllocSlot[v.ID()] = slot
					fl.registerStackRange(slot, 0, resTypes[0])
				}
			case goir.OpTypeAssert:
				resTypes := fl.dataResultTypes(v)
				if len(resTypes) >= 1 && isLargeAggregate(resTypes[0]) {
					slot := allocSlot(max(resTypes[0].Size(), 1), fmt.Sprintf("assert_%d", v.ID()))
					fl.preAllocSlot[v.ID()] = slot
					fl.registerStackRange(slot, 0, resTypes[0])
				}
			case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall, goir.OpPyCall:
				isC, isIndirect, rawSym, _, _, _ := fl.resolveCCallSite(v)
				if isC && !v.HasFlag(goir.FlagNonBlock) && (isIndirect || !isAllowlistedNonBlockingC(rawSym)) {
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
							sretSlot := allocSlot(ls.sretSize, fmt.Sprintf("sret_%d", v.ID()))
							if ls.sretAlign > 1 {
								fl.lirFn.Value(sretSlot).AddFlags(lir.EncodeAlignFlag(ls.sretAlign))
							}
							fl.preSRetSlot[v.ID()] = sretSlot
							for ri, rt := range resTypes {
								if isLargeAggregate(rt) {
									fl.registerStackRange(sretSlot, ls.sretResultOffset[ri], rt)
								}
							}
						} else {
							if sharedSRet == ssa.NoValue {
								sharedSRet = allocSlot(ls.sretSize, "sret_shared")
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
							sharedCmp[0] = allocSlot(at.Size(), "cmpx_shared")
							sharedCmp[1] = allocSlot(at.Size(), "cmpy_shared")
							maxSharedCmp = at.Size()
						} else if at.Size() > maxSharedCmp {
							maxSharedCmp = at.Size()
						}
						fl.preCmpSlot[v.ID()] = sharedCmp
					}
				}
			case goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete, goir.OpMapIterInit, goir.OpMapIterNext:
				fl.allocMapEntrySlots(v, allocSlot)
			case goir.OpMakeIface:
				if v.NumArgs() >= 1 {
					dt := v.Arg(0).Type()
					if !isSingleGoPtrKind(dt) {
						if v.HasFlag(goir.FlagDStack) || isLargeAggregate(dt) {
							slot := allocSlot(max(dt.Size(), 1), fmt.Sprintf("box_%d", v.ID()))
							fl.preBoxSlot[v.ID()] = slot
							fl.registerStackRange(slot, 0, dt)
						} else {
							sz := max(dt.Size(), 1)
							if sharedBox == ssa.NoValue {
								sharedBox = allocSlot(sz, "box_shared")
								maxSharedBox = sz
							} else if sz > maxSharedBox {
								maxSharedBox = sz
							}
							fl.preBoxSlot[v.ID()] = sharedBox
						}
					}
				}
			case goir.OpSliceMake:
				if fl.fusedMakeSlice[v.ID()] {
					continue
				}
				if v.HasFlag(goir.FlagDStack) && v.NumArgs() != 3 {
					elemT := fl.pl.pkg.Type(v.AuxType())
					if elemT.Kind() == goir.TypeSlice {
						elemT = elemT.Elem()
					}
					if elemT.Valid() && !elemT.HasPointers() && elemT.Size() > 0 {
						capArg := v.Arg(0)
						if v.NumArgs() >= 2 {
							capArg = v.Arg(1)
						}
						if capArg.Op() == goir.OpConstInt && capArg.AuxInt() > 0 && capArg.AuxInt() <= 4096/elemT.Size() {
							fl.preAllocSlot[v.ID()] = allocSlot(capArg.AuxInt()*elemT.Size(), fmt.Sprintf("slice_%d", v.ID()))
						}
					}
				}
			case goir.OpMakeClosure:
				if v.HasFlag(goir.FlagDStack) {
					off := fl.tl.wordSize
					fieldOffs := make([]int64, v.NumArgs())
					for i := range v.NumArgs() {
						ft := v.Arg(i).Type()
						off = alignUp(off, max(ft.Align(), 1))
						fieldOffs[i] = off
						off += ft.Size()
					}
					totalSz := alignUp(off, fl.tl.wordSize)
					if totalSz > 0 && totalSz <= 4096 {
						slot := allocSlot(totalSz, fmt.Sprintf("clo_%d", v.ID()))
						fl.preAllocSlot[v.ID()] = slot
						for i := range v.NumArgs() {
							fl.registerStackRange(slot, fieldOffs[i], v.Arg(i).Type())
						}
					}
				}
			case goir.OpSliceAppend:
				if sharedWord == ssa.NoValue {
					sharedWord = allocSlot(fl.tl.wordSize, "word_shared")
				}
				fl.preWordSlot[v.ID()] = sharedWord
			case goir.OpIntrinsic:
				if v.SymName() == "runtime.decoderune" {
					if sharedWord == ssa.NoValue {
						sharedWord = allocSlot(fl.tl.wordSize, "word_shared")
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
							sharedWord = allocSlot(fl.tl.wordSize, "word_shared")
						}
						fl.preWordSlot[v.ID()] = sharedWord
					}
					if sk == goir.TypeSlice && dk == goir.TypeArray && isLargeAggregate(dstT) {
						slot := allocSlot(max(dstT.Size(), 1), fmt.Sprintf("s2a_%d", v.ID()))
						fl.preBoxSlot[v.ID()] = slot
						fl.registerStackRange(slot, 0, dstT)
					}
					if v.HasFlag(goir.FlagStackBuf) {
						if sk == goir.TypeString && dk == goir.TypeSlice && dstT.Elem().Kind() == goir.TypeUint8 {
							if v.Arg(0).Op() == goir.OpConstString {
								if n := int64(len(v.Arg(0).SymName())); n > 0 && n <= goir.MaxStackConstStringBytes {
									fl.preAllocSlot[v.ID()] = allocSlot(n, fmt.Sprintf("str2b_%d", v.ID()))
								}
							} else {
								fl.preAllocSlot[v.ID()] = allocSlot(goir.StackTmpBufBytes, fmt.Sprintf("str2b_%d", v.ID()))
							}
						} else if sk == goir.TypeSlice && srcT.Elem().Kind() == goir.TypeUint8 && dk == goir.TypeString {
							fl.preAllocSlot[v.ID()] = allocSlot(goir.StackTmpBufBytes, fmt.Sprintf("b2str_%d", v.ID()))
						}
					}
				}
			}
		}
	}

	if sharedSRet != ssa.NoValue && maxSharedSRet > 0 {
		fl.lirFn.Value(sharedSRet).AuxInt = maxSharedSRet
		if maxSharedSRetAlign > 1 {
			fl.lirFn.Value(sharedSRet).AddFlags(lir.EncodeAlignFlag(maxSharedSRetAlign))
		}
	}
	if sharedBox != ssa.NoValue && maxSharedBox > 0 {
		fl.lirFn.Value(sharedBox).AuxInt = maxSharedBox
	}
	if sharedCmp[0] != ssa.NoValue && maxSharedCmp > 0 {
		fl.lirFn.Value(sharedCmp[0]).AuxInt = maxSharedCmp
		fl.lirFn.Value(sharedCmp[1]).AuxInt = maxSharedCmp
	}

	if fl.hasDefer {
		fl.deferMask = allocSlot(8, "defer_mask")
		fl.ehSlot = allocSlot(64, "eh_slot")
		for i := range fl.defers {
			for ai, at := range fl.defers[i].argTypes {
				slot := allocSlot(max(at.Size(), 1), fmt.Sprintf("defer_%d_arg%d", i, ai))
				fl.defers[i].argSlots[ai] = slot
				fl.registerStackRange(slot, 0, at)
			}
		}
	}
	if fl.hasBlockingC && fl.pl.opts.GCCaps.NeedsShadowRoots {
		fl.exRootSlot = allocSlot(fl.tl.shadowHeaderSize()+fl.tl.wordSize, "ex_root_slot")
	}
	fl.computeNoInBounds(rpo)
	return nil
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

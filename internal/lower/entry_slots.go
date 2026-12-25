package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/cabi"
	"github.com/xgo-dev/llgo/internal/ssa"
)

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
				fl.registerStackRange(slot, 0, allocT)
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
				switch v.Op() {
				case goir.OpForeignCall:
					if !v.HasFlag(goir.FlagNonBlock) && !cabi.IsAllowlistedNonBlockingC(v.SymName()) {
						fl.hasBlockingC = true
					}
				case goir.OpCall:
					if callee := fl.pl.pkg.Func(v.SymName()); callee.Valid() && callee.Sig().IsNativeFunc() {
						if !v.HasFlag(goir.FlagNonBlock) && !cabi.IsAllowlistedNonBlockingC(v.SymName()) {
							fl.hasBlockingC = true
						}
					}
				}
				resTypes := fl.dataResultTypes(v)
				if len(resTypes) > 0 {
					ls, err := fl.tl.lowerCallSig(nil, resTypes, directive.CallConvGo, false)
					if err != nil {
						return err
					}
					if ls.hasSRet {
						sretSlot := allocSlot(ls.sretSize, fmt.Sprintf("sret_%d", v.ID()))
						fl.preSRetSlot[v.ID()] = sretSlot
						for ri, rt := range resTypes {
							fl.registerStackRange(sretSlot, ls.sretResultOffset[ri], rt)
						}
					}
				}
			case goir.OpChanSend, goir.OpChanRecv:
				fl.allocChanEntrySlot(v, allocSlot)
			case goir.OpCmpEQ, goir.OpCmpNE:
				if v.NumArgs() >= 2 {
					at := v.Arg(0).Type()
					if (at.Kind() == goir.TypeArray || at.Kind() == goir.TypeStruct) && at.Size() > 0 && !isLargeAggregate(at) {
						fl.preCmpSlot[v.ID()] = [2]ssa.ValueID{
							allocSlot(at.Size(), fmt.Sprintf("cmpx_%d", v.ID())),
							allocSlot(at.Size(), fmt.Sprintf("cmpy_%d", v.ID())),
						}
					}
				}
			case goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete, goir.OpMapIterInit, goir.OpMapIterNext:
				fl.allocMapEntrySlots(v, allocSlot)
			case goir.OpMakeIface:
				if v.NumArgs() >= 1 {
					dt := v.Arg(0).Type()
					if !isSingleGoPtrKind(dt) {
						slot := allocSlot(max(dt.Size(), 1), fmt.Sprintf("box_%d", v.ID()))
						fl.preBoxSlot[v.ID()] = slot
						fl.registerStackRange(slot, 0, dt)
					}
				}
			case goir.OpSliceMake:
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
				fl.preWordSlot[v.ID()] = allocSlot(fl.tl.wordSize, fmt.Sprintf("outcap_%d", v.ID()))
			case goir.OpIntrinsic:
				if v.SymName() == "runtime.decoderune" {
					fl.preWordSlot[v.ID()] = allocSlot(fl.tl.wordSize, fmt.Sprintf("outnext_%d", v.ID()))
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
						fl.preWordSlot[v.ID()] = allocSlot(fl.tl.wordSize, fmt.Sprintf("outlen_%d", v.ID()))
					}
					if sk == goir.TypeSlice && dk == goir.TypeArray && isLargeAggregate(dstT) {
						slot := allocSlot(max(dstT.Size(), 1), fmt.Sprintf("s2a_%d", v.ID()))
						fl.preBoxSlot[v.ID()] = slot
						fl.registerStackRange(slot, 0, dstT)
					}
				}
			}
		}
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
	return nil
}

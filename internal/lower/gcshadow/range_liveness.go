package gcshadow

import (
	"math/bits"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type rangeState uint8

const (
	rangeUninit rangeState = iota
	rangeDead
	rangeStrong
	rangeDemand
	rangeUnknown
)

type rangeLivenessPlan struct {
	slotIdx        map[ssa.ValueID]int
	demandEligible []bool
	spDirect       map[ssa.ValueID][]uint64
	spEsc          map[ssa.ValueID][]uint64
	skipEntryZero  map[ssa.ValueID]bool
}

func (p *rangeLivenessPlan) pruneRedundantZeroSlots(sp *shadowPlan) {
	if p == nil || len(p.skipEntryZero) == 0 || sp == nil {
		return
	}
	filter := func(in []ssa.ValueID) []ssa.ValueID {
		out := in[:0]
		for _, s := range in {
			if !p.skipEntryZero[s] {
				out = append(out, s)
			}
		}
		return out
	}
	sp.entryZero = filter(sp.entryZero)
	for i := range sp.regions {
		sp.regions[i].zeroSlots = filter(sp.regions[i].zeroSlots)
	}
}

func (p *rangeLivenessPlan) stateAt(sp ssa.ValueID, sr StackRange) rangeState {
	if p == nil {
		return rangeStrong
	}
	idx, ok := p.slotIdx[sr.Slot]
	if !ok {
		return rangeStrong
	}
	w, bit := idx>>6, uint64(1)<<uint(idx&63)
	if mask := p.spDirect[sp]; len(mask) > w && (mask[w]&bit) != 0 {
		return rangeStrong
	}
	if mask := p.spEsc[sp]; len(mask) > w && (mask[w]&bit) != 0 {
		if p.demandEligible[idx] {
			return rangeDemand
		}
		return rangeStrong
	}
	return rangeDead
}

func bitsOR(dst, src []uint64) bool {
	changed := false
	for i := range dst {
		next := dst[i] | src[i]
		if next != dst[i] {
			dst[i] = next
			changed = true
		}
	}
	return changed
}

func bitsSet(dst []uint64, idx int)   { dst[idx>>6] |= uint64(1) << uint(idx&63) }
func bitsClear(dst []uint64, idx int) { dst[idx>>6] &^= uint64(1) << uint(idx&63) }
func bitsHas(src []uint64, idx int) bool {
	return len(src) > idx>>6 && (src[idx>>6]&(uint64(1)<<uint(idx&63))) != 0
}

func isNonEscapingRuntimeCall(sym string) bool {
	switch sym {
	case "runtime.chansend", "runtime.chanrecvGo", "runtime.chanrecv",
		"runtime.mapassign", "runtime.mapassign_faststr", "runtime.mapassign_fast64", "runtime.mapassign_fast32",
		"runtime.mapdelete", "runtime.mapdelete_faststr", "runtime.mapdelete_fast64", "runtime.mapdelete_fast32",
		"runtime.mapaccess1", "runtime.mapaccess2",
		"runtime.mapaccess1_faststr", "runtime.mapaccess2_faststr",
		"runtime.mapaccess1_fast64", "runtime.mapaccess2_fast64",
		"runtime.mapaccess1_fast32", "runtime.mapaccess2_fast32",
		"runtime.makemap", "runtime.convT",
		"runtime.KeepAlive", "runtime.keepAlive",
		"runtime.ReadMemStats", "runtime.SetFinalizer",
		"runtime.memequal", "runtime.memhash",
		"runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange",
		"runtime.printpointer", "runtime.printslice", "runtime.printstring",
		"runtime.selectgo":
		return true
	}
	return false
}

func isGoCallArgHandoff(preFn *lir.Func, v *lir.Value, argIdx int) bool {
	if v == nil || v.Op != lir.OpCall {
		return false
	}
	sym := v.AuxSym
	if !strings.Contains(sym, ".") ||
		strings.HasPrefix(sym, "runtime.") ||
		strings.HasPrefix(sym, "internal/runtime/") ||
		strings.HasPrefix(sym, "__llgo") ||
		strings.HasPrefix(sym, "llvm.") {
		return false
	}
	if csig, hasSig := preFn.CallSig(v.ID); hasSig {
		if csig.CallConv != lir.CCGo {
			return false
		}
		if argIdx < len(csig.Params) && (csig.Params[argIdx].Attr&(lir.ParamByVal|lir.ParamSRet)) != 0 {
			return false
		}
		return true
	}
	return lir.CallConv(v.AuxInt) == lir.CCGo
}

func isChanRecvOutCall(v *lir.Value) bool {
	return v != nil && v.Op == lir.OpCall &&
		(v.AuxSym == "runtime.chanrecvGo" || v.AuxSym == "runtime.chanrecv") &&
		v.NumArgs() >= 2
}

// analyzeStackRangeLiveness computes per-safepoint direct-use (strong) and
// address-escaped (demand-scanned) liveness bitsets for all StackRange slots.
func analyzeStackRangeLiveness(cgu *lir.CGU, preFn *lir.Func, rpo []ssa.BlockID, reachable []bool, in *Input, activeRanges []StackRange) *rangeLivenessPlan {
	if len(activeRanges) == 0 || len(in.RootInput.Safepoints) == 0 {
		return nil
	}

	slotIdx := make(map[ssa.ValueID]int, len(activeRanges))
	var (
		slotIDs                          []ssa.ValueID
		slotCount                        []int
		slotOffsetZero, slotCoverUnknown []bool
		slotNoDemand                     []bool
		slotCoverBytes                   []int64
	)
	for _, sr := range activeRanges {
		idx, ok := slotIdx[sr.Slot]
		if !ok {
			idx = len(slotIDs)
			slotIdx[sr.Slot] = idx
			slotIDs = append(slotIDs, sr.Slot)
			slotCount = append(slotCount, 1)
			slotOffsetZero = append(slotOffsetZero, sr.Offset == 0)
			if sr.Size > 0 {
				slotCoverBytes = append(slotCoverBytes, sr.Offset+sr.Size)
				slotCoverUnknown = append(slotCoverUnknown, false)
			} else {
				slotCoverBytes = append(slotCoverBytes, preFn.ValAuxInt(sr.Slot))
				slotCoverUnknown = append(slotCoverUnknown, true)
			}
			slotNoDemand = append(slotNoDemand, sr.NoDemand)
		} else {
			slotCount[idx]++
			if sr.Offset != 0 {
				slotOffsetZero[idx] = false
			}
			if sr.Size <= 0 {
				slotCoverUnknown[idx] = true
				slotCoverBytes[idx] = preFn.ValAuxInt(sr.Slot)
			} else if !slotCoverUnknown[idx] && sr.Offset+sr.Size > slotCoverBytes[idx] {
				slotCoverBytes[idx] = sr.Offset + sr.Size
			}
			if sr.NoDemand {
				slotNoDemand[idx] = true
			}
		}
	}
	for i, sid := range slotIDs {
		if sb := preFn.ValAuxInt(sid); slotCoverBytes[i] <= 0 || slotCoverBytes[i] > sb {
			slotCoverBytes[i] = sb
		}
	}
	numSlots := len(slotIDs)
	words := (numSlots + 63) / 64
	demandEligible := make([]bool, numSlots)
	for i := range numSlots {
		demandEligible[i] = slotCount[i] == 1 && slotOffsetZero[i] && !slotNoDemand[i]
	}

	// Build slot provenance bitsets for non-GCRoot LIR values derived from any
	// tracked OpStackAlloc slot using a flat noscan backing slice + int32 row
	// index instead of nVals separate heap allocations. Values already tracked
	// in RootInput.GCRoots are rooted through ShadowFrame.Slots instead, so
	// references from them mark the slot address-escaped rather than directly
	// aliased.
	nVals := preFn.NumValues()
	valSlotIdx := make([]int32, nVals)
	valBits := make([]uint64, 0, min(nVals, max(numSlots*4, 64))*words)
	valRow := func(id ssa.ValueID) []uint64 {
		if int(id) < 0 || int(id) >= nVals {
			return nil
		}
		row := valSlotIdx[id]
		if row == 0 {
			return nil
		}
		off := int(row-1) * words
		return valBits[off : off+words]
	}
	ensureValRow := func(id ssa.ValueID) int {
		row := valSlotIdx[id]
		if row == 0 {
			off := len(valBits)
			if cap(valBits)-off < words {
				nextCap := max(cap(valBits)*2, words*64)
				grown := make([]uint64, off, nextCap)
				copy(grown, valBits)
				valBits = grown
			}
			valBits = valBits[:off+words]
			clear(valBits[off : off+words])
			row = int32(off/words) + 1
			valSlotIdx[id] = row
		}
		return int(row-1) * words
	}
	orValFrom := func(dstID, srcID ssa.ValueID) bool {
		if int(srcID) < 0 || int(srcID) >= nVals || valSlotIdx[srcID] == 0 {
			return false
		}
		dstOff := ensureValRow(dstID)
		srcOff := int(valSlotIdx[srcID]-1) * words
		return bitsOR(valBits[dstOff:dstOff+words], valBits[srcOff:srcOff+words])
	}
	for i, sid := range slotIDs {
		if int(sid) < nVals {
			off := ensureValRow(sid)
			bitsSet(valBits[off:off+words], i)
		}
	}
	for changed := true; changed; {
		changed = false
		for _, bid := range rpo {
			b := preFn.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if in.RootInput.GCRoots[vid] {
					continue
				}
				if base, ok := in.RootInput.BaseOf[vid]; ok {
					if orValFrom(vid, base) {
						changed = true
					}
				}
				switch preFn.ValOp(vid) {
				case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast, lir.OpSelectN:
					if preFn.NumValueArgs(vid) > 0 && orValFrom(vid, preFn.ValueArg(vid, 0)) {
						changed = true
					}
				case lir.OpInsertValue, lir.OpPhi:
					for ai := range preFn.NumValueArgs(vid) {
						if orValFrom(vid, preFn.ValueArg(vid, ai)) {
							changed = true
						}
					}
				case lir.OpSelect:
					for ai := 1; ai < preFn.NumValueArgs(vid); ai++ {
						if orValFrom(vid, preFn.ValueArg(vid, ai)) {
							changed = true
						}
					}
				}
			}
		}
	}

	isFullOverwrite := func(v *lir.Value, sid ssa.ValueID, sIdx int) bool {
		reqBytes := slotCoverBytes[sIdx]
		if reqBytes <= 0 {
			return false
		}
		switch v.Op {
		case lir.OpStore:
			if v.NumArgs() == 2 && v.ArgID(0) == sid {
				val := v.ArgID(1)
				if int(val) < 0 || int(val) >= nVals {
					return false
				}
				if row := valRow(val); row != nil && bitsHas(row, sIdx) {
					return false
				}
				return cgu.Type(preFn.ValTypeID(val)).Size() >= reqBytes
			}
		case lir.OpMemset:
			if v.NumArgs() == 3 && v.ArgID(0) == sid {
				szID := v.ArgID(2)
				if int(szID) < 0 || int(szID) >= nVals {
					return false
				}
				return preFn.ValOp(szID) == lir.OpConstInt && preFn.ValAuxInt(szID) >= reqBytes
			}
		case lir.OpMemcpy, lir.OpMemmove:
			if v.NumArgs() == 3 && v.ArgID(0) == sid {
				src := v.ArgID(1)
				if row := valRow(src); row != nil && bitsHas(row, sIdx) {
					return false
				}
				szID := v.ArgID(2)
				if int(szID) < 0 || int(szID) >= nVals {
					return false
				}
				return preFn.ValOp(szID) == lir.OpConstInt && preFn.ValAuxInt(szID) >= reqBytes
			}
		}
		return false
	}

	// goSRetOutArg reports whether v is a CCGo call whose ParamSRet argument
	// writes directly into a tracked StackRange slot covering all StackRange
	// bytes on that slot without aliasing any other call argument, KeepAlive,
	// or unwind defer-drain read. CCGo callees only populate sretParam right
	// before BlockRet/bRecRet (with zero subsequent safepoints), so the sret
	// slot is dead before and during v and does not escape via ParamSRet.
	goSRetOutArg := func(v *lir.Value, deferDrainLive []uint64) (sretArgIdx int, k int, ok bool) {
		if v == nil || (v.Op != lir.OpCall && v.Op != lir.OpCallIndirect) {
			return -1, -1, false
		}
		csig, hasSig := preFn.CallSig(v.ID)
		if !hasSig || csig.CallConv != lir.CCGo || len(csig.Params) == 0 || (csig.Params[0].Attr&lir.ParamSRet) == 0 {
			return -1, -1, false
		}
		sretArgIdx = 0
		if v.Op == lir.OpCallIndirect {
			sretArgIdx = 1
		}
		if v.NumArgs() <= sretArgIdx {
			return -1, -1, false
		}
		sid := v.ArgID(sretArgIdx)
		k, ok = slotIdx[sid]
		if !ok || slotCoverBytes[k] <= 0 || csig.Params[0].ByValSize < slotCoverBytes[k] {
			return -1, -1, false
		}
		if deferDrainLive != nil && !v.HasFlag(lir.FlagNoUnwind) && bitsHas(deferDrainLive, k) {
			return -1, -1, false
		}
		for _, ka := range in.RootInput.KeepAlives[v.ID] {
			if row := valRow(ka); row != nil && bitsHas(row, k) {
				return -1, -1, false
			}
		}
		for ai := range v.NumArgs() {
			if ai != sretArgIdx {
				if row := valRow(v.ArgID(ai)); row != nil && bitsHas(row, k) {
					return -1, -1, false
				}
			}
		}
		return sretArgIdx, k, true
	}

	hasDeferDrain := in.HasDefer && in.DeferDrainBlk != 0 && int(in.DeferDrainBlk) < preFn.NumBlocks() && reachable[in.DeferDrainBlk]
	nBlocks := preFn.NumBlocks()

	// Precompute OpPhi edge uses (pred -> succ) and GCRoot-phi escapes.
	type edgeKey struct {
		from, to ssa.BlockID
	}
	phiEdgeUse := make(map[edgeKey][]uint64)
	phiEdgeEsc := make(map[edgeKey][]uint64)
	for _, bid := range rpo {
		b := preFn.Block(bid)
		nPreds := b.NumPreds()
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if preFn.ValOp(vid) != lir.OpPhi {
				break
			}
			isRootPhi := in.RootInput.GCRoots[vid]
			for pi := range min(nPreds, preFn.NumValueArgs(vid)) {
				pred := b.Pred(pi)
				if !reachable[pred] {
					continue
				}
				argRow := valRow(preFn.ValueArg(vid, pi))
				if argRow == nil {
					continue
				}
				k := edgeKey{from: pred, to: bid}
				u := phiEdgeUse[k]
				if u == nil {
					u = make([]uint64, words)
					phiEdgeUse[k] = u
				}
				bitsOR(u, argRow)
				if isRootPhi {
					e := phiEdgeEsc[k]
					if e == nil {
						e = make([]uint64, words)
						phiEdgeEsc[k] = e
					}
					bitsOR(e, argRow)
				}
			}
		}
	}

	// Backward dataflow for direct slot liveness using flat backing storage.
	directInBuf := make([]uint64, nBlocks*words)
	directIn := func(bid ssa.BlockID) []uint64 {
		off := int(bid) * words
		return directInBuf[off : off+words]
	}
	spDirect := make(map[ssa.ValueID][]uint64, len(in.RootInput.Safepoints))
	spDirectBuf := make([]uint64, 0, len(in.RootInput.Safepoints)*words)
	chanRecvKilled := make([]bool, numSlots)
	fullOverwriteSeen := make([]bool, numSlots)
	cur := make([]uint64, words)
	spTmp := make([]uint64, words)
	kaMaskBuf := make([]uint64, words)

	runBackwardBlock := func(bid ssa.BlockID, recordSP bool) bool {
		clear(cur)
		b := preFn.Block(bid)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !reachable[succ] {
				continue
			}
			bitsOR(cur, directIn(succ))
			if u := phiEdgeUse[edgeKey{from: bid, to: succ}]; u != nil {
				bitsOR(cur, u)
			}
		}
		for ci := range b.NumControls() {
			if row := valRow(b.Control(ci)); row != nil {
				bitsOR(cur, row)
			}
		}
		var vVal lir.Value
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			preFn.FillValue(b.ValueID(pos), &vVal)
			v := &vVal
			if v.Op == lir.OpPhi {
				continue
			}
			var deferDrainLive []uint64
			if hasDeferDrain && (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) && !v.HasFlag(lir.FlagNoUnwind) {
				deferDrainLive = directIn(in.DeferDrainBlk)
				bitsOR(cur, deferDrainLive)
			}
			sretArgIdx, sretSlotK, isSRetOut := goSRetOutArg(v, deferDrainLive)
			if isSRetOut {
				bitsClear(cur, sretSlotK)
				if recordSP {
					fullOverwriteSeen[sretSlotK] = true
				}
			}
			hasKA := false
			if kas := in.RootInput.KeepAlives[v.ID]; len(kas) > 0 {
				for _, ka := range kas {
					if row := valRow(ka); row != nil {
						bitsOR(cur, row)
						if recordSP {
							if !hasKA {
								clear(kaMaskBuf)
								hasKA = true
							}
							bitsOR(kaMaskBuf, row)
						}
					}
				}
			}
			if recordSP && in.RootInput.Safepoints[v.ID] {
				copy(spTmp, cur)
				for ai := range v.NumArgs() {
					if isSRetOut && ai == sretArgIdx {
						continue
					}
					row := valRow(v.ArgID(ai))
					if row == nil {
						continue
					}
					handoff := isGoCallArgHandoff(preFn, v, ai)
					for w, word := range row {
						for m := word; m != 0; m &= m - 1 {
							bit := m & -m
							sIdx := (w << 6) + bits.TrailingZeros64(bit)
							if !handoff || !demandEligible[sIdx] || (hasKA && bitsHas(kaMaskBuf, sIdx)) {
								spTmp[w] |= bit
							}
						}
					}
				}
				off := len(spDirectBuf)
				spDirectBuf = append(spDirectBuf, spTmp...)
				spDirect[v.ID] = spDirectBuf[off : off+words]
			}
			// Apply kills and direct uses moving before v.
			if isSRetOut {
				for ai := range v.NumArgs() {
					if ai != sretArgIdx {
						if row := valRow(v.ArgID(ai)); row != nil {
							bitsOR(cur, row)
						}
					}
				}
				continue
			}
			if isChanRecvOutCall(v) {
				if k, ok := slotIdx[v.ArgID(1)]; ok {
					bitsClear(cur, k)
					chanRecvKilled[k] = true
				}
				for ai := range v.NumArgs() {
					if ai != 1 {
						if row := valRow(v.ArgID(ai)); row != nil {
							bitsOR(cur, row)
						}
					}
				}
				continue
			}
			switch v.Op {
			case lir.OpStore:
				if v.NumArgs() == 2 {
					if k, ok := slotIdx[v.ArgID(0)]; ok && isFullOverwrite(v, v.ArgID(0), k) {
						bitsClear(cur, k)
						fullOverwriteSeen[k] = true
					}
					if row := valRow(v.ArgID(1)); row != nil {
						bitsOR(cur, row)
					}
				}
			case lir.OpMemset:
				if v.NumArgs() == 3 {
					if k, ok := slotIdx[v.ArgID(0)]; ok && isFullOverwrite(v, v.ArgID(0), k) {
						bitsClear(cur, k)
						fullOverwriteSeen[k] = true
					}
				}
			case lir.OpMemcpy, lir.OpMemmove:
				if v.NumArgs() == 3 {
					if k, ok := slotIdx[v.ArgID(0)]; ok && isFullOverwrite(v, v.ArgID(0), k) {
						bitsClear(cur, k)
						fullOverwriteSeen[k] = true
					}
					for ai := 1; ai < 3; ai++ {
						if row := valRow(v.ArgID(ai)); row != nil {
							bitsOR(cur, row)
						}
					}
				}
			case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast:
				// Pure address derivation; reads/escapes are tracked via valRow(v.ID).
			default:
				for ai := range v.NumArgs() {
					if row := valRow(v.ArgID(ai)); row != nil {
						bitsOR(cur, row)
					}
				}
			}
		}
		return bitsOR(directIn(bid), cur)
	}

	for changed := true; changed; {
		changed = false
		for i := len(rpo) - 1; i >= 0; i-- {
			if runBackwardBlock(rpo[i], false) {
				changed = true
			}
		}
	}
	for _, bid := range rpo {
		runBackwardBlock(bid, true)
	}

	// Forward dataflow for address-escaped stack slots using flat backing storage.
	escInBuf := make([]uint64, nBlocks*words)
	escOutBuf := make([]uint64, nBlocks*words)
	escIn := func(bid ssa.BlockID) []uint64 {
		off := int(bid) * words
		return escInBuf[off : off+words]
	}
	escOut := func(bid ssa.BlockID) []uint64 {
		off := int(bid) * words
		return escOutBuf[off : off+words]
	}
	spEsc := make(map[ssa.ValueID][]uint64, len(in.RootInput.Safepoints))
	spEscBuf := make([]uint64, 0, len(in.RootInput.Safepoints)*words)

	runForwardBlock := func(bid ssa.BlockID, recordSP bool) bool {
		copy(cur, escIn(bid))
		b := preFn.Block(bid)
		changed := false
		var vVal lir.Value
		for pos := range b.NumValues() {
			preFn.FillValue(b.ValueID(pos), &vVal)
			v := &vVal
			if v.Op == lir.OpPhi {
				continue
			}
			if v.Op == lir.OpCall || v.Op == lir.OpCallIndirect {
				// Direct Go call handoff exposes &slot to the callee during the call itself.
				for ai := range v.NumArgs() {
					if row := valRow(v.ArgID(ai)); row != nil && isGoCallArgHandoff(preFn, v, ai) {
						bitsOR(cur, row)
					}
				}
				if hasDeferDrain && !v.HasFlag(lir.FlagNoUnwind) {
					if bitsOR(escIn(in.DeferDrainBlk), cur) {
						changed = true
					}
				}
				if recordSP && in.RootInput.Safepoints[v.ID] {
					off := len(spEscBuf)
					spEscBuf = append(spEscBuf, cur...)
					spEsc[v.ID] = spEscBuf[off : off+words]
				}
				if !(v.Op == lir.OpCall && isNonEscapingRuntimeCall(v.AuxSym)) {
					var deferDrainLive []uint64
					if hasDeferDrain && !v.HasFlag(lir.FlagNoUnwind) {
						deferDrainLive = directIn(in.DeferDrainBlk)
					}
					sretArgIdx, _, isSRetOut := goSRetOutArg(v, deferDrainLive)
					for ai := range v.NumArgs() {
						if isSRetOut && ai == sretArgIdx {
							continue
						}
						if row := valRow(v.ArgID(ai)); row != nil {
							bitsOR(cur, row)
						}
					}
				}
				continue
			}
			if kas := in.RootInput.KeepAlives[v.ID]; len(kas) > 0 {
				for _, ka := range kas {
					if row := valRow(ka); row != nil {
						bitsOR(cur, row)
					}
				}
			}
			if recordSP && in.RootInput.Safepoints[v.ID] {
				off := len(spEscBuf)
				spEscBuf = append(spEscBuf, cur...)
				spEsc[v.ID] = spEscBuf[off : off+words]
			}
			switch v.Op {
			case lir.OpSelect:
				if in.RootInput.GCRoots[v.ID] {
					for ai := 1; ai < v.NumArgs(); ai++ {
						if row := valRow(v.ArgID(ai)); row != nil {
							bitsOR(cur, row)
						}
					}
				}
			case lir.OpInsertValue:
				if in.RootInput.GCRoots[v.ID] {
					for ai := range v.NumArgs() {
						if row := valRow(v.ArgID(ai)); row != nil {
							bitsOR(cur, row)
						}
					}
				}
			case lir.OpStore, lir.OpAtomicStore, lir.OpAtomicRMW:
				if v.NumArgs() >= 2 {
					if row := valRow(v.ArgID(1)); row != nil {
						bitsOR(cur, row)
					}
				}
			case lir.OpAtomicCmpXchg:
				for ai := 1; ai < min(v.NumArgs(), 3); ai++ {
					if row := valRow(v.ArgID(ai)); row != nil {
						bitsOR(cur, row)
					}
				}
			case lir.OpPtrToInt:
				if v.NumArgs() >= 1 {
					if row := valRow(v.ArgID(0)); row != nil {
						bitsOR(cur, row)
					}
				}
			}
		}
		if bitsOR(escOut(bid), cur) {
			changed = true
		}
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !reachable[succ] {
				continue
			}
			if bitsOR(escIn(succ), escOut(bid)) {
				changed = true
			}
			if e := phiEdgeEsc[edgeKey{from: bid, to: succ}]; e != nil {
				if bitsOR(escIn(succ), e) {
					changed = true
				}
			}
		}
		return changed
	}

	for changed := true; changed; {
		changed = false
		for _, bid := range rpo {
			if runForwardBlock(bid, false) {
				changed = true
			}
		}
	}
	for _, bid := range rpo {
		runForwardBlock(bid, true)
	}

	// Any slot that has a full-size overwrite (OpStore/OpMemset/OpMemcpy/OpMemmove,
	// not chan-recv out-param) and is dead at function entry (directIn(0) == 0)
	// cannot be read, escaped, or observed live at any safepoint before every
	// byte has been overwritten, so prologue entry zeroing is redundant.
	var skipEntryZero map[ssa.ValueID]bool
	entryDirect := directIn(0)
	for sIdx, sid := range slotIDs {
		if fullOverwriteSeen[sIdx] && !chanRecvKilled[sIdx] && !bitsHas(entryDirect, sIdx) {
			if skipEntryZero == nil {
				skipEntryZero = make(map[ssa.ValueID]bool)
			}
			skipEntryZero[sid] = true
		}
	}

	return &rangeLivenessPlan{
		slotIdx:        slotIdx,
		demandEligible: demandEligible,
		spDirect:       spDirect,
		spEsc:          spEsc,
		skipEntryZero:  skipEntryZero,
	}
}

package goir

import "github.com/xgo-dev/llgo/internal/ssa"

const maxLocalChanCap int64 = 1 << 30

type chanFlowState struct {
	reached    bool
	active     bool
	mustClosed bool
	mayClosed  bool
	minCnt     int64
	maxCnt     int64
}

type chanUseSite struct {
	vid    ssa.ValueID
	argIdx int
}

// markLocalNonBlockChans analyzes function-local buffered channels created by
// OpChanMake with a positive compile-time constant capacity that provably never
// escape fb (never stored to memory, passed to calls/go/defer, returned, placed
// in a select/phi, or boxed). For each strictly private channel, a forward CFG
// interval analysis computes sound [minCnt, maxCnt] bounds and closedness at
// every program point, setting FlagNonBlock on OpChanSend when maxCnt < cap and
// !mayClosed, and on OpChanRecv when minCnt >= 1 || mustClosed.
func markLocalNonBlockChans(fb *FuncBuilder) {
	if fb == nil || fb.rec == nil || len(fb.rec.blocks) == 0 {
		return
	}
	rec := fb.rec
	if rec.policy&PolicyNoSplit != 0 {
		return
	}

	type chanCand struct {
		makeID ssa.ValueID
		capVal int64
	}
	var cands []chanCand
	for i := 1; i < len(rec.values); i++ {
		vd := &rec.values[i]
		if vd.op != OpChanMake || vd.argLen < 1 {
			continue
		}
		capVal, ok := constPosChanCap(rec, rec.args[vd.argOff])
		if ok {
			cands = append(cands, chanCand{makeID: vd.id, capVal: capVal})
		}
	}
	if len(cands) == 0 {
		return
	}

	// Build use lists (both value operands and block terminator controls) once.
	uses := make([][]chanUseSite, len(rec.values))
	ctrlUsed := make([]bool, len(rec.values))
	for bi := range rec.blocks {
		bd := &rec.blocks[bi]
		for _, vid := range bd.values {
			vd := &rec.values[vid]
			args := rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			for ai, a := range args {
				if a != ssa.NoValue && int(a) < len(uses) {
					uses[a] = append(uses[a], chanUseSite{vid: vid, argIdx: ai})
				}
			}
			if vd.mem != ssa.NoValue && int(vd.mem) < len(uses) {
				uses[vd.mem] = append(uses[vd.mem], chanUseSite{vid: vid, argIdx: -1})
			}
		}
		for _, c := range bd.controls {
			if c != ssa.NoValue && int(c) < len(ctrlUsed) {
				ctrlUsed[c] = true
			}
		}
	}

	for _, cand := range cands {
		aliases, hasSendOrRecv, ok := collectPrivateChanAliases(rec, cand.makeID, uses, ctrlUsed)
		if !ok || !hasSendOrRecv {
			continue
		}
		analyzeAndMarkPrivateChan(rec, cand.makeID, cand.capVal, aliases)
	}
}

func constPosChanCap(rec *funcData, vid ssa.ValueID) (int64, bool) {
	if vid == ssa.NoValue || int(vid) >= len(rec.values) {
		return 0, false
	}
	vd := &rec.values[vid]
	if vd.op != OpConstInt || !rec.pkg.validTypeID(vd.typeID) {
		return 0, false
	}
	t := rec.pkg.Type(vd.typeID)
	switch t.Kind() {
	case TypeInt, TypeInt8, TypeInt16, TypeInt32, TypeInt64:
		if vd.auxInt > 0 && vd.auxInt <= maxLocalChanCap {
			return vd.auxInt, true
		}
	case TypeUint, TypeUint8, TypeUint16, TypeUint32, TypeUint64, TypeUintptr:
		u := uint64(vd.auxInt)
		if u > 0 && u <= uint64(maxLocalChanCap) {
			return int64(u), true
		}
	}
	return 0, false
}

func collectPrivateChanAliases(
	rec *funcData,
	makeID ssa.ValueID,
	uses [][]chanUseSite,
	ctrlUsed []bool,
) (aliases map[ssa.ValueID]bool, hasSendOrRecv bool, ok bool) {
	if ctrlUsed[makeID] {
		return nil, false, false
	}
	aliases = make(map[ssa.ValueID]bool, 4)
	var work []ssa.ValueID

	// OpChanMake returns a tuple (chan T, mem); extract its data projection(s).
	for _, u := range uses[makeID] {
		uv := &rec.values[u.vid]
		if uv.op != OpSelectN || u.argIdx != 0 {
			return nil, false, false
		}
		if uv.auxInt == 0 {
			if !aliases[uv.id] {
				aliases[uv.id] = true
				work = append(work, uv.id)
			}
			continue
		}
		// Any non-zero projection must be the trailing memory token.
		if !rec.pkg.validTypeID(uv.typeID) || !rec.pkg.Type(uv.typeID).IsMemory() {
			return nil, false, false
		}
	}
	if len(work) == 0 {
		return nil, false, false
	}

	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		if ctrlUsed[cur] {
			return nil, false, false
		}
		for _, u := range uses[cur] {
			uv := &rec.values[u.vid]
			switch uv.op {
			case OpChanSend:
				if u.argIdx != 0 {
					return nil, false, false
				}
				hasSendOrRecv = true
			case OpChanRecv:
				if u.argIdx != 0 {
					return nil, false, false
				}
				hasSendOrRecv = true
			case OpChanClose, OpChanLen, OpChanCap, OpNilCheck:
				if u.argIdx != 0 {
					return nil, false, false
				}
			case OpCmpEQ, OpCmpNE:
				// Identity comparison does not escape the channel.
			case OpConvert:
				// Allow pure unidirectional channel conversions (chan T -> chan<- T / <-chan T).
				if u.argIdx != 0 || uv.mem != ssa.NoValue || !rec.pkg.validTypeID(uv.typeID) {
					return nil, false, false
				}
				if rec.pkg.Type(uv.typeID).Kind() != TypeChan {
					return nil, false, false
				}
				if !aliases[uv.id] {
					aliases[uv.id] = true
					work = append(work, uv.id)
				}
			default:
				return nil, false, false
			}
		}
	}
	return aliases, hasSendOrRecv, true
}

func stepPrivateChanState(rec *funcData, st chanFlowState, vd *valueData, makeID ssa.ValueID, capVal int64, aliases map[ssa.ValueID]bool) chanFlowState {
	if vd.id == makeID {
		return chanFlowState{reached: true, active: true}
	}
	if !st.active || vd.argLen < 1 {
		return st
	}
	chArg := rec.args[vd.argOff]
	if !aliases[chArg] {
		return st
	}
	switch vd.op {
	case OpChanSend:
		if st.minCnt < capVal {
			st.minCnt++
		}
		if st.maxCnt < capVal {
			st.maxCnt++
		}
	case OpChanRecv:
		if st.minCnt > 0 {
			st.minCnt--
		}
		if st.maxCnt > 0 {
			st.maxCnt--
		}
	case OpChanClose:
		st.mustClosed = true
		st.mayClosed = true
	}
	return st
}

func analyzeAndMarkPrivateChan(rec *funcData, makeID ssa.ValueID, capVal int64, aliases map[ssa.ValueID]bool) {
	numBlocks := len(rec.blocks)
	in := make([]chanFlowState, numBlocks)
	changes := make([]int, numBlocks)
	in[0] = chanFlowState{reached: true}

	for changed := true; changed; {
		changed = false
		for bi := range numBlocks {
			st := in[bi]
			if !st.reached {
				continue
			}
			bd := &rec.blocks[bi]
			for _, vid := range bd.values {
				st = stepPrivateChanState(rec, st, &rec.values[vid], makeID, capVal, aliases)
			}
			for _, edge := range bd.succs {
				succ := int(edge.b)
				old := in[succ]
				if !old.reached {
					in[succ] = st
					changes[succ]++
					changed = true
					continue
				}
				merged := chanFlowState{
					reached: true,
					active:  old.active && st.active,
				}
				if merged.active {
					merged.minCnt = min(old.minCnt, st.minCnt)
					merged.maxCnt = max(old.maxCnt, st.maxCnt)
					merged.mustClosed = old.mustClosed && st.mustClosed
					merged.mayClosed = old.mayClosed || st.mayClosed
					if changes[succ] >= 2 {
						if merged.maxCnt > old.maxCnt {
							merged.maxCnt = capVal
						}
						if merged.minCnt < old.minCnt {
							merged.minCnt = 0
						}
					}
				}
				if merged != old {
					in[succ] = merged
					changes[succ]++
					changed = true
				}
			}
		}
	}

	// Final pass: mark every provably non-blocking OpChanSend / OpChanRecv.
	for bi := range numBlocks {
		st := in[bi]
		if !st.reached {
			continue
		}
		bd := &rec.blocks[bi]
		for _, vid := range bd.values {
			vd := &rec.values[vid]
			if st.active && vd.argLen >= 1 && aliases[rec.args[vd.argOff]] {
				switch vd.op {
				case OpChanSend:
					if !st.mayClosed && st.maxCnt < capVal {
						vd.flags |= FlagNonBlock
					}
				case OpChanRecv:
					if st.minCnt >= 1 || st.mustClosed {
						vd.flags |= FlagNonBlock
					}
				}
			}
			st = stepPrivateChanState(rec, st, vd, makeID, capVal, aliases)
		}
	}
}

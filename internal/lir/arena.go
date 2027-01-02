package lir

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// SymID is a 1-based index into Func.syms (0 represents the empty string "").
type SymID uint32

// valueData is the compact, pointer-free (Go GC noscan) backing record for one
// physical SSA instruction in Func.values (56 bytes, 0 pointers).
type valueData struct {
	auxInt   int64
	blockID  ssa.BlockID
	typeID   TypeID
	argOff   uint32
	auxSymID SymID
	flags    uint32
	loc      SrcLoc
	inlSite  int32
	scope    int32
	op       Op
	argLen   uint16
}

// blockData is the compact, pointer-free (Go GC noscan) backing record for one
// basic block in Func.blocks (72 bytes, 0 pointers). All variable-length block
// lists live in flat pointer-free function-level arenas on Func.
type blockData struct {
	valOff    uint32
	valLen    uint32
	valCap    uint32
	predOff   uint32
	predLen   uint32
	predCap   uint32
	succOff   uint32
	succLen   uint32
	ctrlOff   uint32
	ctrlLen   uint32
	caseOff   uint32
	caseLen   uint32
	termLoc   SrcLoc
	termInl   int32
	termScope int32
	kind      BlockKind
}

// callSigRef maps one call instruction ValueID to its deduplicated FuncSig
// index in Func.callSigPool (8 bytes, 0 pointers, Go GC noscan).
type callSigRef struct {
	valID ssa.ValueID
	sigID uint32
}

func (f *Func) internSym(s string) SymID {
	if s == "" {
		return 0
	}
	if f.symIdx == nil {
		f.symIdx = make(map[string]SymID, len(f.syms)+8)
		for i, existing := range f.syms {
			f.symIdx[existing] = SymID(i + 1)
		}
	}
	if id, ok := f.symIdx[s]; ok {
		return id
	}
	if uint64(len(f.syms)) >= uint64(math.MaxUint32) {
		panic("lir: Func.syms exceeds uint32 capacity")
	}
	id := SymID(len(f.syms) + 1)
	f.syms = append(f.syms, s)
	f.symIdx[s] = id
	return id
}

func (f *Func) symName(id SymID) string {
	if id == 0 || uint64(id) > uint64(len(f.syms)) {
		return ""
	}
	return f.syms[id-1]
}

func appendCallSigKey(buf []byte, sig FuncSig) []byte {
	buf = binary.AppendUvarint(buf, uint64(sig.CallConv))
	if sig.Variadic {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	buf = binary.AppendUvarint(buf, uint64(len(sig.Params)))
	for _, p := range sig.Params {
		buf = binary.AppendUvarint(buf, uint64(p.TypeID))
		buf = binary.AppendUvarint(buf, uint64(p.LogicalType))
		buf = binary.AppendUvarint(buf, uint64(p.Attr))
		buf = binary.AppendUvarint(buf, uint64(p.Sign))
		buf = binary.AppendVarint(buf, p.ByValSize)
		buf = binary.AppendVarint(buf, p.DerefBytes)
	}
	buf = binary.AppendUvarint(buf, uint64(len(sig.Results)))
	for _, r := range sig.Results {
		buf = binary.AppendUvarint(buf, uint64(r))
	}
	buf = binary.AppendUvarint(buf, uint64(len(sig.ResultSpecs)))
	for _, rs := range sig.ResultSpecs {
		buf = binary.AppendUvarint(buf, uint64(rs.TypeID))
		buf = binary.AppendUvarint(buf, uint64(rs.LogicalType))
		buf = binary.AppendUvarint(buf, uint64(rs.Sign))
	}
	return buf
}

func (f *Func) internCallSig(sig FuncSig) uint32 {
	var stackBuf [256]byte
	if f.callSigIdx == nil {
		f.callSigIdx = make(map[string]uint32, len(f.callSigPool)+8)
		for i, existing := range f.callSigPool {
			k := appendCallSigKey(stackBuf[:0], existing)
			f.callSigIdx[string(k)] = uint32(i)
		}
	}
	key := appendCallSigKey(stackBuf[:0], sig)
	if id, ok := f.callSigIdx[string(key)]; ok {
		return id
	}
	if uint64(len(f.callSigPool)) >= uint64(math.MaxUint32) {
		panic("lir: Func.callSigPool exceeds uint32 capacity")
	}
	id := uint32(len(f.callSigPool))
	f.callSigPool = append(f.callSigPool, FuncSig{
		CallConv:    sig.CallConv,
		Variadic:    sig.Variadic,
		Params:      slices.Clone(sig.Params),
		Results:     slices.Clone(sig.Results),
		ResultSpecs: slices.Clone(sig.ResultSpecs),
	})
	f.callSigIdx[string(key)] = id
	return id
}

func (f *Func) lookupCallSigRef(id ssa.ValueID) (uint32, bool) {
	refs := f.callSigRefs
	lo, hi := 0, len(refs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if refs[mid].valID < id {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(refs) && refs[lo].valID == id {
		return refs[lo].sigID, true
	}
	return 0, false
}

func (f *Func) blockValues(b *blockData) []ssa.ValueID {
	if b.valLen == 0 {
		return nil
	}
	return f.blockVals[b.valOff : b.valOff+b.valLen]
}

func (f *Func) blockPredsSlice(b *blockData) []ssa.BlockID {
	if b.predLen == 0 {
		return nil
	}
	return f.blockPreds[b.predOff : b.predOff+b.predLen]
}

func (f *Func) blockSuccsSlice(b *blockData) []ssa.BlockID {
	if b.succLen == 0 {
		return nil
	}
	return f.blockSuccs[b.succOff : b.succOff+b.succLen]
}

func (f *Func) blockControlsSlice(b *blockData) []ssa.ValueID {
	if b.ctrlLen == 0 {
		return nil
	}
	return f.blockControls[b.ctrlOff : b.ctrlOff+b.ctrlLen]
}

func (f *Func) blockSwCasesSlice(b *blockData) []int64 {
	if b.caseLen == 0 {
		return nil
	}
	return f.blockSwCases[b.caseOff : b.caseOff+b.caseLen]
}

func (f *Func) appendBlockVal(blk ssa.BlockID, id ssa.ValueID) {
	b := &f.blocks[blk]
	if b.valLen < b.valCap {
		f.blockVals[b.valOff+b.valLen] = id
		b.valLen++
		return
	}
	tail := uint32(len(f.blockVals))
	if uint64(tail) >= uint64(math.MaxUint32) {
		panic("lir: Func.blockVals arena exceeds uint32 capacity")
	}
	if b.valLen == 0 {
		b.valOff = tail
		f.blockVals = append(f.blockVals, id)
		b.valLen = 1
		b.valCap = 1
		return
	}
	if b.valOff+b.valCap == tail {
		f.blockVals = append(f.blockVals, id)
		b.valLen++
		b.valCap++
		return
	}
	newCap := b.valLen * 2
	if newCap < 4 {
		newCap = 4
	}
	if uint64(tail)+uint64(newCap) > uint64(math.MaxUint32) {
		panic("lir: Func.blockVals arena exceeds uint32 capacity")
	}
	oldOff, oldLen := b.valOff, b.valLen
	f.blockVals = slices.Grow(f.blockVals, int(newCap))
	f.blockVals = f.blockVals[:tail+newCap]
	copy(f.blockVals[tail:tail+oldLen], f.blockVals[oldOff:oldOff+oldLen])
	f.blockVals[tail+oldLen] = id
	b.valOff = tail
	b.valLen = oldLen + 1
	b.valCap = newCap
}

func (f *Func) appendBlockPred(tgt, pred ssa.BlockID) {
	b := &f.blocks[tgt]
	if b.predLen < b.predCap {
		f.blockPreds[b.predOff+b.predLen] = pred
		b.predLen++
		return
	}
	tail := uint32(len(f.blockPreds))
	if uint64(tail) >= uint64(math.MaxUint32) {
		panic("lir: Func.blockPreds arena exceeds uint32 capacity")
	}
	if b.predLen == 0 {
		b.predOff = tail
		f.blockPreds = append(f.blockPreds, pred)
		b.predLen = 1
		b.predCap = 1
		return
	}
	if b.predOff+b.predCap == tail {
		f.blockPreds = append(f.blockPreds, pred)
		b.predLen++
		b.predCap++
		return
	}
	newCap := b.predLen * 2
	if newCap < 4 {
		newCap = 4
	}
	if uint64(tail)+uint64(newCap) > uint64(math.MaxUint32) {
		panic("lir: Func.blockPreds arena exceeds uint32 capacity")
	}
	oldOff, oldLen := b.predOff, b.predLen
	f.blockPreds = slices.Grow(f.blockPreds, int(newCap))
	f.blockPreds = f.blockPreds[:tail+newCap]
	copy(f.blockPreds[tail:tail+oldLen], f.blockPreds[oldOff:oldOff+oldLen])
	f.blockPreds[tail+oldLen] = pred
	b.predOff = tail
	b.predLen = oldLen + 1
	b.predCap = newCap
}

// compactBlockArenas packs block-level arenas tightly in block-ID order when
// out-of-order block construction or alloca hoisting left slack, reclaiming
// temporary relocation gaps and normalizing arena layout across EncodeCGU/DecodeCGU.
func (f *Func) compactBlockArenas() {
	if len(f.blocks) == 0 {
		f.blockVals = nil
		f.blockPreds = nil
		f.blockSuccs = nil
		f.blockControls = nil
		f.blockSwCases = nil
		return
	}
	var totalVals, totalPreds, totalSuccs, totalCtrls, totalCases uint32
	valsPacked, predsPacked, succsPacked, ctrlsPacked, casesPacked := true, true, true, true, true
	for i := range f.blocks {
		b := &f.blocks[i]
		if b.valLen == 0 {
			if b.valOff != 0 || b.valCap != 0 {
				b.valOff, b.valCap = 0, 0
			}
		} else {
			if b.valOff != totalVals || b.valCap != b.valLen {
				valsPacked = false
			}
			totalVals += b.valLen
		}
		if b.predLen == 0 {
			if b.predOff != 0 || b.predCap != 0 {
				b.predOff, b.predCap = 0, 0
			}
		} else {
			if b.predOff != totalPreds || b.predCap != b.predLen {
				predsPacked = false
			}
			totalPreds += b.predLen
		}
		if b.succLen == 0 {
			b.succOff = 0
		} else {
			if b.succOff != totalSuccs {
				succsPacked = false
			}
			totalSuccs += b.succLen
		}
		if b.ctrlLen == 0 {
			b.ctrlOff = 0
		} else {
			if b.ctrlOff != totalCtrls {
				ctrlsPacked = false
			}
			totalCtrls += b.ctrlLen
		}
		if b.caseLen == 0 {
			b.caseOff = 0
		} else {
			if b.caseOff != totalCases {
				casesPacked = false
			}
			totalCases += b.caseLen
		}
	}
	if totalVals == 0 {
		f.blockVals = nil
	} else if !valsPacked || uint32(len(f.blockVals)) != totalVals {
		out := make([]ssa.ValueID, 0, totalVals)
		for i := range f.blocks {
			b := &f.blocks[i]
			if b.valLen == 0 {
				b.valOff, b.valCap = 0, 0
				continue
			}
			off := uint32(len(out))
			out = append(out, f.blockVals[b.valOff:b.valOff+b.valLen]...)
			b.valOff, b.valCap = off, b.valLen
		}
		f.blockVals = out
	}
	if totalPreds == 0 {
		f.blockPreds = nil
	} else if !predsPacked || uint32(len(f.blockPreds)) != totalPreds {
		out := make([]ssa.BlockID, 0, totalPreds)
		for i := range f.blocks {
			b := &f.blocks[i]
			if b.predLen == 0 {
				b.predOff, b.predCap = 0, 0
				continue
			}
			off := uint32(len(out))
			out = append(out, f.blockPreds[b.predOff:b.predOff+b.predLen]...)
			b.predOff, b.predCap = off, b.predLen
		}
		f.blockPreds = out
	}
	if totalSuccs == 0 {
		f.blockSuccs = nil
	} else if !succsPacked || uint32(len(f.blockSuccs)) != totalSuccs {
		out := make([]ssa.BlockID, 0, totalSuccs)
		for i := range f.blocks {
			b := &f.blocks[i]
			if b.succLen == 0 {
				b.succOff = 0
				continue
			}
			off := uint32(len(out))
			out = append(out, f.blockSuccs[b.succOff:b.succOff+b.succLen]...)
			b.succOff = off
		}
		f.blockSuccs = out
	}
	if totalCtrls == 0 {
		f.blockControls = nil
	} else if !ctrlsPacked || uint32(len(f.blockControls)) != totalCtrls {
		out := make([]ssa.ValueID, 0, totalCtrls)
		for i := range f.blocks {
			b := &f.blocks[i]
			if b.ctrlLen == 0 {
				b.ctrlOff = 0
				continue
			}
			off := uint32(len(out))
			out = append(out, f.blockControls[b.ctrlOff:b.ctrlOff+b.ctrlLen]...)
			b.ctrlOff = off
		}
		f.blockControls = out
	}
	if totalCases == 0 {
		f.blockSwCases = nil
	} else if !casesPacked || uint32(len(f.blockSwCases)) != totalCases {
		out := make([]int64, 0, totalCases)
		for i := range f.blocks {
			b := &f.blocks[i]
			if b.caseLen == 0 {
				b.caseOff = 0
				continue
			}
			off := uint32(len(out))
			out = append(out, f.blockSwCases[b.caseOff:b.caseOff+b.caseLen]...)
			b.caseOff = off
		}
		f.blockSwCases = out
	}
}

func (f *Func) deleteCallSig(id ssa.ValueID) {
	refs := f.callSigRefs
	lo, hi := 0, len(refs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if refs[mid].valID < id {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(refs) && refs[lo].valID == id {
		f.callSigRefs = slices.Delete(refs, lo, lo+1)
	}
}

func (f *Func) compactCallSigPool() {
	if len(f.callSigRefs) == 0 {
		f.callSigPool = nil
		f.callSigRefs = nil
		return
	}
	// Check whether callSigPool is already compact and in first-seen callSigRefs order.
	sigMap := make([]uint32, len(f.callSigPool))
	var next uint32
	ordered := true
	for _, ref := range f.callSigRefs {
		enc := sigMap[ref.sigID]
		if enc == 0 {
			if ref.sigID != next {
				ordered = false
			}
			next++
			sigMap[ref.sigID] = next
		}
	}
	if ordered && int(next) == len(f.callSigPool) {
		return
	}
	newPool := make([]FuncSig, next)
	for oldID, enc := range sigMap {
		if enc != 0 {
			newPool[enc-1] = f.callSigPool[oldID]
		}
	}
	for i := range f.callSigRefs {
		f.callSigRefs[i].sigID = sigMap[f.callSigRefs[i].sigID] - 1
	}
	f.callSigPool = newPool
}

func (f *Func) sealForFreeze() {
	if f == nil {
		return
	}
	f.symIdx = nil
	f.callSigIdx = nil
	f.compactBlockArenas()
	f.compactCallSigPool()
	if len(f.args) == 0 {
		f.args = nil
	}
	if len(f.syms) == 0 {
		f.syms = nil
	}
}

// Zero-allocation value and block accessors directly over Func's noscan arenas.

func (f *Func) ValOp(id ssa.ValueID) Op               { return f.values[id].op }
func (f *Func) ValTypeID(id ssa.ValueID) TypeID       { return f.values[id].typeID }
func (f *Func) ValType(id ssa.ValueID) PhysType       { return f.cgu.Type(f.values[id].typeID) }
func (f *Func) ValBlockID(id ssa.ValueID) ssa.BlockID { return f.values[id].blockID }
func (f *Func) ValAuxInt(id ssa.ValueID) int64        { return f.values[id].auxInt }
func (f *Func) ValAuxSymID(id ssa.ValueID) SymID      { return f.values[id].auxSymID }
func (f *Func) ValAuxSym(id ssa.ValueID) string       { return f.symName(f.values[id].auxSymID) }
func (f *Func) ValFlags(id ssa.ValueID) uint32        { return f.values[id].flags }
func (f *Func) ValHasFlag(id ssa.ValueID, flag uint32) bool {
	return f.values[id].flags&flag != 0
}
func (f *Func) ValLoc(id ssa.ValueID) SrcLoc    { return f.values[id].loc }
func (f *Func) ValInlSite(id ssa.ValueID) int32 { return f.values[id].inlSite }
func (f *Func) ValScope(id ssa.ValueID) int32   { return f.values[id].scope }

// FillValue populates caller-owned dst from Func.values[id] without heap
// allocation (for read-only interop with helpers taking *Value).
func (f *Func) FillValue(id ssa.ValueID, dst *Value) {
	vd := &f.values[id]
	*dst = Value{
		ID:      id,
		BlockID: vd.blockID,
		Op:      vd.op,
		TypeID:  vd.typeID,
		AuxInt:  vd.auxInt,
		AuxSym:  f.symName(vd.auxSymID),
		Flags:   vd.flags,
		Loc:     vd.loc,
		InlSite: vd.inlSite,
		Scope:   vd.scope,
		fn:      f,
	}
}

func (f *Func) SetValueFlags(id ssa.ValueID, flags uint32) {
	f.requireMutable()
	f.values[id].flags = flags
}

func (f *Func) AddValueFlags(id ssa.ValueID, flags uint32) {
	f.requireMutable()
	f.values[id].flags |= flags
}

func (f *Func) ClearValueFlags(id ssa.ValueID, flags uint32) {
	f.requireMutable()
	f.values[id].flags &^= flags
}

func (f *Func) SetValueAuxInt(id ssa.ValueID, auxInt int64) {
	f.requireMutable()
	f.values[id].auxInt = auxInt
}

func (f *Func) SetValueAuxSym(id ssa.ValueID, auxSym string) {
	f.requireMutable()
	f.values[id].auxSymID = f.internSym(auxSym)
}

func (f *Func) SetValueLoc(id ssa.ValueID, loc SrcLoc) {
	f.requireMutable()
	f.values[id].loc = loc
}

func (f *Func) SetValueInlSite(id ssa.ValueID, site int32) {
	f.requireMutable()
	f.values[id].inlSite = site
}

func (f *Func) SetValueScope(id ssa.ValueID, scope int32) {
	f.requireMutable()
	f.values[id].scope = scope
}

func (f *Func) BlockKind(id ssa.BlockID) BlockKind { return f.blocks[id].kind }
func (f *Func) BlockNumValues(id ssa.BlockID) int  { return int(f.blocks[id].valLen) }
func (f *Func) BlockValueID(id ssa.BlockID, i int) ssa.ValueID {
	b := &f.blocks[id]
	return f.blockVals[b.valOff : b.valOff+b.valLen][i]
}
func (f *Func) BlockNumPreds(id ssa.BlockID) int { return int(f.blocks[id].predLen) }
func (f *Func) BlockPred(id ssa.BlockID, i int) ssa.BlockID {
	b := &f.blocks[id]
	return f.blockPreds[b.predOff : b.predOff+b.predLen][i]
}
func (f *Func) BlockNumSuccs(id ssa.BlockID) int { return int(f.blocks[id].succLen) }
func (f *Func) BlockSucc(id ssa.BlockID, i int) ssa.BlockID {
	b := &f.blocks[id]
	return f.blockSuccs[b.succOff : b.succOff+b.succLen][i]
}
func (f *Func) BlockNumControls(id ssa.BlockID) int { return int(f.blocks[id].ctrlLen) }
func (f *Func) BlockControl(id ssa.BlockID, i int) ssa.ValueID {
	b := &f.blocks[id]
	return f.blockControls[b.ctrlOff : b.ctrlOff+b.ctrlLen][i]
}
func (f *Func) BlockNumSwitchCases(id ssa.BlockID) int { return int(f.blocks[id].caseLen) }
func (f *Func) BlockSwitchCase(id ssa.BlockID, i int) int64 {
	b := &f.blocks[id]
	return f.blockSwCases[b.caseOff : b.caseOff+b.caseLen][i]
}
func (f *Func) BlockTermLoc(id ssa.BlockID) SrcLoc    { return f.blocks[id].termLoc }
func (f *Func) BlockTermInlSite(id ssa.BlockID) int32 { return f.blocks[id].termInl }
func (f *Func) BlockTermScope(id ssa.BlockID) int32   { return f.blocks[id].termScope }

// NumCallSigs returns the number of call sites with explicit signatures on f.
func (f *Func) NumCallSigs() int { return len(f.callSigRefs) }

// NumUniqueCallSigs returns the number of deduplicated FuncSig entries on f.
func (f *Func) NumUniqueCallSigs() int { return len(f.callSigPool) }

// NumUniqueSyms returns the number of deduplicated symbol strings interned on f.
func (f *Func) NumUniqueSyms() int { return len(f.syms) }

package lower

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// pureDStackCleanupInfo describes a defer-free dstack-owning function whose
// Tier-2 OpLandingPad blocks all match the canonical dstack cleanup template
// emitted by getDStackCleanupLPad + gcshadow. Such functions can consolidate
// all Tier-2 unwinds into a single shared dstackUnwindIncluding exit per
// active shadow state without per-invoke landingpads or ehTakeUnwind/ehSetUnwind
// round-trips, while keeping a single sound B1 fault landingpad when needed.
type pureDStackCleanupInfo struct {
	active                 bool
	anchorSlot             ssa.ValueID
	lpadBlks               []bool
	needEntryShadowRestore bool
	existingEntrySavedTop  ssa.ValueID
}

func findDStackAnchorSlot(preFn *lir.Func) ssa.ValueID {
	if preFn == nil || preFn.NumBlocks() == 0 {
		return ssa.NoValue
	}
	b0 := preFn.Block(0)
	for vi := range b0.NumValues() {
		v := preFn.Value(b0.ValueID(vi))
		if v.Op == lir.OpStackAlloc && v.AuxSym == "dstack_anchor" {
			return v.ID
		}
	}
	return ssa.NoValue
}

func isEntryPrePushLoad(preFn *lir.Func, id ssa.ValueID) bool {
	if id == ssa.NoValue || preFn.ValueBlock(id) != 0 {
		return false
	}
	v := preFn.Value(id)
	if v.Op != lir.OpLoad || v.NumArgs() != 1 {
		return false
	}
	b0 := preFn.Block(0)
	for vi := range b0.NumValues() {
		cur := preFn.Value(b0.ValueID(vi))
		if cur.ID == id {
			return true
		}
		if isRetFlagGCPush(cur) {
			return false
		}
	}
	return false
}

func matchPureDStackLPad(
	preFn *lir.Func,
	b *lir.Block,
	anchorSlot ssa.ValueID,
) (ok bool, hasShadowRestore bool, savedTop ssa.ValueID) {
	savedTop = ssa.NoValue
	if b.Kind() != lir.BlockUnreachable || b.NumValues() < 5 {
		return false, false, ssa.NoValue
	}
	v0 := preFn.Value(b.ValueID(0))
	if v0.Op != lir.OpLandingPad || v0.HasFlag(lir.FlagNativeEH) {
		return false, false, ssa.NoValue
	}
	exID := v0.ID
	idx := 1

	// Optional gcshadow shadowTop restore store emitted right after OpLandingPad.
	if idx < b.NumValues() {
		v := preFn.Value(b.ValueID(idx))
		if v.Op == lir.OpStore && v.NumArgs() == 2 && v.ArgID(0) != anchorSlot {
			stored := preFn.Value(v.ArgID(1))
			if stored.Op == lir.OpStackAlloc && stored.AuxSym == "gc_shadow_frame" && preFn.ValueBlock(stored.ID) == 0 {
				hasShadowRestore = true
				idx++
			} else if isEntryPrePushLoad(preFn, stored.ID) {
				hasShadowRestore = true
				savedTop = stored.ID
				idx++
			} else {
				return false, false, ssa.NoValue
			}
		}
	}

	// ds = load dstack_anchor
	if idx >= b.NumValues() {
		return false, false, ssa.NoValue
	}
	vLoad := preFn.Value(b.ValueID(idx))
	if vLoad.Op != lir.OpLoad || vLoad.NumArgs() != 1 || vLoad.ArgID(0) != anchorSlot {
		return false, false, ssa.NoValue
	}
	dsID := vLoad.ID
	idx++

	// Optional local null constant before store null, dstack_anchor.
	if idx < b.NumValues() && preFn.Value(b.ValueID(idx)).Op == lir.OpConstNull {
		idx++
	}
	if idx >= b.NumValues() {
		return false, false, ssa.NoValue
	}
	vStore := preFn.Value(b.ValueID(idx))
	if vStore.Op != lir.OpStore || vStore.NumArgs() != 2 ||
		vStore.ArgID(0) != anchorSlot || preFn.Value(vStore.ArgID(1)).Op != lir.OpConstNull {
		return false, false, ssa.NoValue
	}
	idx++

	// call runtime.dstackUnwindIncluding(ds)
	if idx >= b.NumValues() {
		return false, false, ssa.NoValue
	}
	vCall := preFn.Value(b.ValueID(idx))
	if vCall.Op != lir.OpCall || vCall.AuxSym != "runtime.dstackUnwindIncluding" ||
		vCall.NumArgs() != 1 || vCall.ArgID(0) != dsID {
		return false, false, ssa.NoValue
	}
	idx++

	// Zero or more trailing runtime.gcPop calls before OpResume.
	for idx < b.NumValues() && isRetFlagGCPop(preFn.Value(b.ValueID(idx))) {
		hasShadowRestore = true
		idx++
	}

	if idx != b.NumValues()-1 {
		return false, false, ssa.NoValue
	}
	vRes := preFn.Value(b.ValueID(idx))
	if vRes.Op != lir.OpResume || vRes.NumArgs() != 1 || vRes.ArgID(0) != exID {
		return false, false, ssa.NoValue
	}
	return true, hasShadowRestore, savedTop
}

func analyzePureDStackCleanup(preFn *lir.Func, needs retFlagEHNeeds) pureDStackCleanupInfo {
	if !needs.hasTier2LPad || needs.hasNativeTier3 || preFn == nil || preFn.NumBlocks() == 0 {
		return pureDStackCleanupInfo{anchorSlot: ssa.NoValue, existingEntrySavedTop: ssa.NoValue}
	}
	anchorSlot := findDStackAnchorSlot(preFn)
	if anchorSlot == ssa.NoValue {
		return pureDStackCleanupInfo{anchorSlot: ssa.NoValue, existingEntrySavedTop: ssa.NoValue}
	}

	nBlocks := preFn.NumBlocks()
	lpadBlks := make([]bool, nBlocks)
	matchedCount := 0
	needEntryShadowRestore := false
	existingSavedTop := ssa.NoValue

	for bi := range nBlocks {
		b := preFn.Block(ssa.BlockID(bi))
		hasLPadOrResume := false
		for vi := range b.NumValues() {
			v := preFn.Value(b.ValueID(vi))
			if v.Op == lir.OpLandingPad || v.Op == lir.OpResume {
				hasLPadOrResume = true
			}
			if isRetFlagGCPush(v) {
				needEntryShadowRestore = true
			}
		}
		if !hasLPadOrResume {
			continue
		}
		ok, hasRest, savedTop := matchPureDStackLPad(preFn, b, anchorSlot)
		if !ok {
			return pureDStackCleanupInfo{anchorSlot: ssa.NoValue, existingEntrySavedTop: ssa.NoValue}
		}
		lpadBlks[bi] = true
		matchedCount++
		if hasRest {
			needEntryShadowRestore = true
		}
		if savedTop != ssa.NoValue {
			if existingSavedTop == ssa.NoValue {
				existingSavedTop = savedTop
			} else if existingSavedTop != savedTop {
				return pureDStackCleanupInfo{anchorSlot: ssa.NoValue, existingEntrySavedTop: ssa.NoValue}
			}
		}
	}
	if matchedCount == 0 {
		return pureDStackCleanupInfo{anchorSlot: ssa.NoValue, existingEntrySavedTop: ssa.NoValue}
	}

	// Every edge into a matched lpad block must be a non-native BlockInvoke unwind edge.
	for bi := range nBlocks {
		b := preFn.Block(ssa.BlockID(bi))
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if !lpadBlks[s] {
				continue
			}
			if b.Kind() != lir.BlockInvoke || si != 1 || b.NumControls() == 0 ||
				preFn.Value(b.Control(0)).HasFlag(lir.FlagNativeEH) {
				return pureDStackCleanupInfo{anchorSlot: ssa.NoValue, existingEntrySavedTop: ssa.NoValue}
			}
		}
	}

	return pureDStackCleanupInfo{
		active:                 true,
		anchorSlot:             anchorSlot,
		lpadBlks:               lpadBlks,
		needEntryShadowRestore: needEntryShadowRestore,
		existingEntrySavedTop:  existingSavedTop,
	}
}

func pureDStackHasTier2Invoke(preFn *lir.Func, rpo []ssa.BlockID, info pureDStackCleanupInfo) bool {
	if !info.active {
		return false
	}
	for _, bid := range rpo {
		b := preFn.Block(bid)
		if b.Kind() != lir.BlockInvoke || b.NumSuccs() < 2 || !info.lpadBlks[b.Succ(1)] {
			continue
		}
		if b.NumControls() > 0 {
			cv := preFn.Value(b.Control(0))
			if cv.HasFlag(lir.FlagNativeEH) || cv.HasFlag(lir.FlagNoUnwind) {
				continue
			}
		}
		return true
	}
	return false
}

func emitPureDStackUnwindCall(
	postFn *lir.Func,
	blk ssa.BlockID,
	types retFlagEHTypes,
	anchorVal ssa.ValueID,
	volatile bool,
) {
	ds := postFn.AddValue(blk, lir.OpLoad, types.ptrT, types.ptrAlign, "", anchorVal)
	nullP := postFn.AddValue(blk, lir.OpConstNull, types.ptrT, 0, "")
	st := postFn.AddValue(blk, lir.OpStore, types.voidT, types.ptrAlign, "", anchorVal, nullP)
	if volatile {
		postFn.Value(ds).AddFlags(lir.FlagVolatile)
		postFn.Value(st).AddFlags(lir.FlagVolatile)
	}
	call := postFn.AddValue(blk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.dstackUnwindIncluding", ds)
	postFn.Value(call).AddFlags(lir.FlagNoUnwind)
}

func emitPureDStackB1FaultLP(
	postFn *lir.Func,
	b1FaultLP ssa.BlockID,
	types retFlagEHTypes,
	tlsLayout gc.TLSLayout,
	anchorVal ssa.ValueID,
	b1EntrySavedTop ssa.ValueID,
	entryWrapTok ssa.ValueID,
	coroUnwRet bool,
	needSavedDepth bool,
	trackDepth bool,
	emitDepthRestore func(ssa.BlockID),
	emitDepthDelta func(ssa.BlockID, lir.Op) ssa.ValueID,
	emitZeroOrCoroRet func(ssa.BlockID),
) (usedGTLS bool) {
	rawEx := postFn.AddValue(b1FaultLP, lir.OpLandingPad, types.ptrT, 0, "__llgo_eh_personality")
	postFn.Value(rawEx).AddFlags(lir.FlagNativeEH)
	if needSavedDepth {
		emitDepthRestore(b1FaultLP)
	}
	if b1EntrySavedTop != ssa.NoValue {
		usedGTLS = true
		tlsAddr := postFn.AddValue(b1FaultLP, lir.OpSymAddr, types.ptrT, tlsLayout.GCFrameOffset, "runtime.gTLS")
		_ = postFn.AddValue(b1FaultLP, lir.OpStore, types.voidT, types.ptrAlign, "", tlsAddr, b1EntrySavedTop)
	}
	ex3 := postFn.AddValue(b1FaultLP, lir.OpCall, types.ptrT, int64(lir.CCGo), "runtime.ehBridgeCatchNative", rawEx)
	postFn.Value(ex3).AddFlags(lir.FlagNoUnwind)
	emitPureDStackUnwindCall(postFn, b1FaultLP, types, anchorVal, true)
	if entryWrapTok != ssa.NoValue {
		lv := postFn.AddValue(b1FaultLP, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehLeaveWrap", entryWrapTok)
		postFn.Value(lv).AddFlags(lir.FlagNoUnwind)
	}
	if trackDepth {
		emitDepthDelta(b1FaultLP, lir.OpISub)
	}
	if !coroUnwRet {
		_ = postFn.AddValue(b1FaultLP, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehResumeFaultOrSetUnwind", ex3)
	} else {
		setU := postFn.AddValue(b1FaultLP, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehSetUnwind", ex3)
		postFn.Value(setU).AddFlags(lir.FlagNoUnwind)
	}
	emitZeroOrCoroRet(b1FaultLP)
	return usedGTLS
}

// computePreTrapSafeShadowFrames returns the set of entry-block
// gc_shadow_frame allocas in preFn proven safe to keep pushed across a
// terminal AttrPrePopTrap call: either the frame has zero ShadowFrame.Ranges,
// or every initial non-null shadow.range.base stored before gcPushN points into
// a stack slot explicitly zeroed via OpMemset(..., 0, size) before the push.
func computePreTrapSafeShadowFrames(preFn *lir.Func) map[ssa.ValueID]bool {
	if preFn == nil || preFn.NumBlocks() == 0 {
		return nil
	}
	var frames map[ssa.ValueID]bool
	b0 := preFn.Block(0)
	var b0Zeroed map[ssa.ValueID]bool
	seenPushInB0 := false
	for vi := range b0.NumValues() {
		v := preFn.Value(b0.ValueID(vi))
		if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
			if frames == nil {
				frames = make(map[ssa.ValueID]bool, 2)
			}
			frames[v.ID] = true
			continue
		}
		if isRetFlagGCPush(v) {
			seenPushInB0 = true
		}
		if !seenPushInB0 {
			if slot := fullZeroMemsetSlot(preFn, v); slot != ssa.NoValue {
				if b0Zeroed == nil {
					b0Zeroed = make(map[ssa.ValueID]bool, 4)
				}
				b0Zeroed[slot] = true
			}
		}
	}
	if len(frames) == 0 {
		return nil
	}
	for bi := range preFn.NumBlocks() {
		b := preFn.Block(ssa.BlockID(bi))
		var blkZeroed map[ssa.ValueID]bool
		for vi := range b.NumValues() {
			v := preFn.Value(b.ValueID(vi))
			if slot := fullZeroMemsetSlot(preFn, v); slot != ssa.NoValue {
				if blkZeroed == nil {
					blkZeroed = make(map[ssa.ValueID]bool, 4)
				}
				blkZeroed[slot] = true
				continue
			}
			if v.Op != lir.OpStore || v.NumArgs() < 2 {
				continue
			}
			dst := preFn.Value(v.ArgID(0))
			if dst.Op != lir.OpFieldPtr || dst.AuxSym != "shadow.range.base" || dst.NumArgs() != 1 || !frames[dst.ArgID(0)] {
				continue
			}
			val := preFn.Value(v.ArgID(1))
			if val.Op == lir.OpConstNull {
				continue
			}
			// Only push-time initial range.base stores (before gcPushN in the same block)
			// can expose an uninitialized SkipZero slot before any real safepoint.
			if !blockHasGCPushAfter(preFn, b, vi, dst.ArgID(0)) {
				continue
			}
			root := unwrapFieldPtrRoot(preFn, val.ID)
			if !b0Zeroed[root] && !blkZeroed[root] {
				delete(frames, dst.ArgID(0))
			}
		}
	}
	return frames
}

func fullZeroMemsetSlot(preFn *lir.Func, v *lir.Value) ssa.ValueID {
	if v.Op != lir.OpMemset || v.NumArgs() < 3 {
		return ssa.NoValue
	}
	dst := preFn.Value(v.ArgID(0))
	if dst.Op != lir.OpStackAlloc || preFn.ValueBlock(dst.ID) != 0 {
		return ssa.NoValue
	}
	fill := preFn.Value(v.ArgID(1))
	sz := preFn.Value(v.ArgID(2))
	if fill.Op == lir.OpConstInt && fill.AuxInt == 0 && sz.Op == lir.OpConstInt && sz.AuxInt >= dst.AuxInt {
		return dst.ID
	}
	return ssa.NoValue
}

func blockHasGCPushAfter(preFn *lir.Func, b *lir.Block, pos int, frameID ssa.ValueID) bool {
	for k := pos + 1; k < b.NumValues(); k++ {
		w := preFn.Value(b.ValueID(k))
		if isRetFlagGCPush(w) && w.ArgID(1) == frameID {
			return true
		}
	}
	return false
}

func unwrapFieldPtrRoot(preFn *lir.Func, id ssa.ValueID) ssa.ValueID {
	for depth := 0; depth < 4 && id != ssa.NoValue; depth++ {
		v := preFn.Value(id)
		if v.Op == lir.OpFieldPtr && v.NumArgs() == 1 {
			id = v.ArgID(0)
			continue
		}
		break
	}
	return id
}

// isPreTrapElidableGCPop reports whether a runtime.gcPop immediately preceding
// a terminal AttrPrePopTrap unwinding call in a BlockUnreachable block can be
// elided so the trap shares the enclosing shadow state's unwind exit pop.
func isPreTrapElidableGCPop(
	preFn *lir.Func,
	ob *lir.Block,
	vi int,
	invokeCtrl ssa.ValueID,
	curShadow []shadowPair,
	mappedTLS, mappedFrame, preFrame ssa.ValueID,
	facts *ipa.ProgramFacts,
	cguNoUnwind map[string]bool,
	wordSize int64,
	rttiSizes map[string]uint64,
	zeroRangeFrames map[ssa.ValueID]bool,
) bool {
	if ob.Kind() != lir.BlockUnreachable || vi != ob.NumValues()-2 || len(curShadow) == 0 {
		return false
	}
	if !zeroRangeFrames[preFrame] || curShadow[len(curShadow)-1] != (shadowPair{tls: mappedTLS, frame: mappedFrame}) {
		return false
	}
	nextV := preFn.Value(ob.ValueID(vi + 1))
	if nextV.Op != lir.OpCall || nextV.ID == invokeCtrl || isFatalAbortSym(nextV.AuxSym) {
		return false
	}
	if !rtcontract.HasAttr(nextV.AuxSym, rtcontract.AttrPrePopTrap) {
		return false
	}
	return !isReturnFlagNonUnwindingCall(nextV, facts, cguNoUnwind) &&
		!isCallSiteSafeNoPanicSliceOrStrOp(preFn, nextV, wordSize, rttiSizes)
}

func buildCGURTTISizes(cgu *lir.CGU, wordSize int64) map[string]uint64 {
	if cgu == nil || (wordSize != 4 && wordSize != 8) {
		return nil
	}
	var out map[string]uint64
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if g.ExternDecl || len(g.Data) < int(wordSize) ||
			(!strings.HasPrefix(g.Sym, "rtti.type.") && !strings.HasPrefix(g.Sym, "rtti.llgo.gc.") && !strings.HasPrefix(g.Sym, "rtti.llgo.noscan.")) {
			continue
		}
		if hasRelocBefore(g.Relocs, wordSize) {
			continue
		}
		if out == nil {
			out = make(map[string]uint64, 32)
		}
		if wordSize == 8 {
			out[g.Sym] = binary.LittleEndian.Uint64(g.Data[:8])
		} else {
			out[g.Sym] = uint64(binary.LittleEndian.Uint32(g.Data[:4]))
		}
	}
	return out
}

func hasRelocBefore(relocs []lir.Reloc, limit int64) bool {
	for _, rel := range relocs {
		if rel.Offset < limit {
			return true
		}
	}
	return false
}

func resolveRTTIElemSize(fn *lir.Func, argID ssa.ValueID, rttiSizes map[string]uint64) (uint64, bool) {
	v := fn.Value(argID)
	if v.Op == lir.OpConstNull {
		return 1, true
	}
	if v.Op != lir.OpSymAddr || v.AuxInt != 0 {
		return 0, false
	}
	if rest, ok := strings.CutPrefix(v.AuxSym, "rtti.llgo.noscan."); ok {
		if n, err := strconv.ParseUint(rest, 10, 64); err == nil {
			return n, true
		}
	}
	sz, ok := rttiSizes[v.AuxSym]
	return sz, ok
}

type retFlagShadowExit struct {
	blk    ssa.BlockID
	shadow []shadowPair
}

func getRetFlagShadowExit(postFn *lir.Func, entries *[]retFlagShadowExit, active []shadowPair) ssa.BlockID {
	for i := range *entries {
		if len((*entries)[i].shadow) == len(active) {
			match := true
			for j := range active {
				if (*entries)[i].shadow[j] != active[j] {
					match = false
					break
				}
			}
			if match {
				return (*entries)[i].blk
			}
		}
	}
	blk := postFn.AddBlock()
	cp := make([]shadowPair, len(active))
	copy(cp, active)
	*entries = append(*entries, retFlagShadowExit{blk: blk, shadow: cp})
	return blk
}

func emitRetFlagZeroOrCoroRet(cgu *lir.CGU, postFn *lir.Func, blk ssa.BlockID, coroUnwRet bool) {
	resTys := postFn.Spec.Sig.Results
	var rets []ssa.ValueID
	if len(resTys) > 0 {
		rets = make([]ssa.ValueID, len(resTys))
		if coroUnwRet && len(resTys) == 1 && cgu.Type(resTys[0]).Kind() == lir.PhysI32 {
			rets[0] = postFn.AddValue(blk, lir.OpConstInt, resTys[0], retFlagCoroUnwindCode, "")
		} else {
			for i, rt := range resTys {
				if cgu.Type(rt).Kind() == lir.PhysPtr {
					rets[i] = postFn.AddValue(blk, lir.OpConstNull, rt, 0, "")
				} else {
					rets[i] = postFn.AddValue(blk, lir.OpConstZero, rt, 0, "")
				}
			}
		}
	}
	postFn.SetBlock(blk, lir.BlockRet, rets, nil)
}

func finalizePureDStackExits(
	postFn *lir.Func,
	dstackUnwExits []retFlagShadowExit,
	injectB1, b1AnchorInTier2 bool,
	b1Tier2Take, b1FaultLP ssa.BlockID,
	types retFlagEHTypes,
	tlsLayout gc.TLSLayout,
	anchorVal, b1EntrySavedTop, entryWrapTokPre ssa.ValueID,
	valMap []ssa.ValueID,
	coroUnwRet, needSavedDepth, trackDepth bool,
	getUnwExit func([]shadowPair) ssa.BlockID,
	emitDepthRestore func(ssa.BlockID),
	emitDepthDelta func(ssa.BlockID, lir.Op) ssa.ValueID,
	emitZeroOrCoroRet func(ssa.BlockID),
) bool {
	if !injectB1 {
		if len(dstackUnwExits) == 0 {
			return false
		}
		if len(dstackUnwExits) == 1 {
			blk := dstackUnwExits[0].blk
			emitPureDStackUnwindCall(postFn, blk, types, anchorVal, false)
			postFn.SetBlock(blk, lir.BlockPlain, nil, []ssa.BlockID{getUnwExit(dstackUnwExits[0].shadow)})
			return false
		}
		// Multiple shadow states share a single dstackUnwindIncluding block by
		// popping any active shadow frame first (dstackUnwindIncluding is
		// //go:nosplit //go:nowritebarrierrec and never triggers GC).
		bSharedDStack := postFn.AddBlock()
		emitPureDStackUnwindCall(postFn, bSharedDStack, types, anchorVal, false)
		postFn.SetBlock(bSharedDStack, lir.BlockPlain, nil, []ssa.BlockID{getUnwExit(nil)})
		for i := range dstackUnwExits {
			blk := dstackUnwExits[i].blk
			active := dstackUnwExits[i].shadow
			for si := len(active) - 1; si >= 0; si-- {
				p := active[si]
				pop := postFn.AddValue(blk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.gcPop", p.tls, p.frame)
				postFn.Value(pop).AddFlags(lir.FlagNoUnwind)
			}
			postFn.SetBlock(blk, lir.BlockPlain, nil, []ssa.BlockID{bSharedDStack})
		}
		return false
	}

	wrapTok := ssa.NoValue
	if entryWrapTokPre != ssa.NoValue {
		wrapTok = valMap[entryWrapTokPre]
	}
	if !b1AnchorInTier2 {
		// No reachable Tier-2 invokes target the dstack lpads; b1Tier2Take is
		// unused (mark unreachable) and b1FaultLP is anchored from b0.
		postFn.SetBlock(b1Tier2Take, lir.BlockUnreachable, nil, nil)
		return emitPureDStackB1FaultLP(
			postFn, b1FaultLP, types, tlsLayout, anchorVal, b1EntrySavedTop, wrapTok,
			coroUnwRet, needSavedDepth, trackDepth, emitDepthRestore, emitDepthDelta, emitZeroOrCoroRet,
		)
	}

	// Unify all Tier-2 dstack unwinds and the single B1 fault landingpad into
	// one shared cleanup block: 1 ehFaultAnchor, 1 ehTakeUnwind, 1 ehBridgeCatchNative,
	// 1 dstackUnwindIncluding, 1 entrySavedTop restore (0 gcPop), 1 ehResumeFaultOrSetUnwind.
	bShared := postFn.AddBlock()
	bTakeCont := postFn.AddBlock()
	anc := postFn.AddValue(b1Tier2Take, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehFaultAnchor")
	postFn.Value(anc).AddFlags(lir.FlagCold | lir.FlagNoInline | lir.FlagNativeEH)
	postFn.SetBlock(b1Tier2Take, lir.BlockInvoke, []ssa.ValueID{anc}, []ssa.BlockID{bTakeCont, b1FaultLP})

	ex2 := postFn.AddValue(bTakeCont, lir.OpCall, types.ptrT, int64(lir.CCGo), "runtime.ehTakeUnwind")
	postFn.Value(ex2).AddFlags(lir.FlagNoUnwind)
	postFn.SetBlock(bTakeCont, lir.BlockPlain, nil, []ssa.BlockID{bShared})

	rawEx := postFn.AddValue(b1FaultLP, lir.OpLandingPad, types.ptrT, 0, "__llgo_eh_personality")
	postFn.Value(rawEx).AddFlags(lir.FlagNativeEH)
	if needSavedDepth {
		emitDepthRestore(b1FaultLP)
	}
	ex3 := postFn.AddValue(b1FaultLP, lir.OpCall, types.ptrT, int64(lir.CCGo), "runtime.ehBridgeCatchNative", rawEx)
	postFn.Value(ex3).AddFlags(lir.FlagNoUnwind)
	postFn.SetBlock(b1FaultLP, lir.BlockPlain, nil, []ssa.BlockID{bShared})

	exPhi := postFn.AddValue(bShared, lir.OpPhi, types.ptrT, 0, "", ex2, ex3)
	usedGTLS := false
	if b1EntrySavedTop != ssa.NoValue {
		usedGTLS = true
		tlsAddr := postFn.AddValue(bShared, lir.OpSymAddr, types.ptrT, tlsLayout.GCFrameOffset, "runtime.gTLS")
		_ = postFn.AddValue(bShared, lir.OpStore, types.voidT, types.ptrAlign, "", tlsAddr, b1EntrySavedTop)
	}
	emitPureDStackUnwindCall(postFn, bShared, types, anchorVal, true)
	if wrapTok != ssa.NoValue {
		lv := postFn.AddValue(bShared, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehLeaveWrap", wrapTok)
		postFn.Value(lv).AddFlags(lir.FlagNoUnwind)
	}
	if trackDepth {
		emitDepthDelta(bShared, lir.OpISub)
	}
	if !coroUnwRet {
		_ = postFn.AddValue(bShared, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehResumeFaultOrSetUnwind", exPhi)
	} else {
		setU := postFn.AddValue(bShared, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehSetUnwind", exPhi)
		postFn.Value(setU).AddFlags(lir.FlagNoUnwind)
	}
	emitZeroOrCoroRet(bShared)
	return usedGTLS
}

package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// verifyPlanGCRoots performs a fail-closed GC root liveness audit on plan right
// after coroutine frame slot coloring and packing. It independently recomputes
// live-across pointer values at every suspend site and verifies that:
//  1. Every live pointer value across every suspend site has a valid GC root
//     slot in F$frame (or is safely rematerializable from rooted values across
//     that site), never dropped and never placed in a scalar slot.
//  2. Every pointer word of every live pointer value falls within [0, PtrData)
//     and has its exact bit set in PtrBitmap.
//  3. No live pointer slot is listed in DeadPtrSlot at that suspend site.
//  4. No two co-live values at any suspend site share a slot, and no slot mixes
//     pointer-bearing and scalar values or conflicting composite pointer maps.
//  5. Any active dstack anchor is rooted in F$frame across every dominated
//     suspend site with matching HasDStackAnchor / DStackAnchorOffset metadata.
func verifyPlanGCRoots(pkg *goir.Package, fn goir.Func, plan *funcPlan) error {
	if plan == nil || plan.layout == nil || len(plan.sites) == 0 {
		return nil
	}
	fl := plan.layout
	ws := fl.ABI.WordSize
	uintptrEscapes := fn.HasUintptrEscapes()

	if len(fl.Sites) != len(plan.sites) {
		return fmt.Errorf("coro root verify %s: layout sites=%d != plan sites=%d",
			fn.Sym(), len(fl.Sites), len(plan.sites))
	}
	if len(plan.slotCast) != len(fl.Slots) {
		return fmt.Errorf("coro root verify %s: slotCast len=%d != slots len=%d",
			fn.Sym(), len(plan.slotCast), len(fl.Slots))
	}

	// 1. Verify slot-level type/pointer-layout homogeneity (no pointer/scalar aliasing).
	slotMember := make(map[ssa.ValueID]int, len(plan.valToSlot))
	for si, sl := range fl.Slots {
		var refRelWords []int64
		for vi, vid := range sl.Values {
			if prev, dup := slotMember[vid]; dup && prev != si {
				return fmt.Errorf("coro root verify %s: value %s listed in multiple slots (%d and %d)",
					fn.Sym(), vid, prev, si)
			}
			slotMember[vid] = si
			if mapped, ok := plan.valToSlot[vid]; !ok || mapped != si {
				return fmt.Errorf("coro root verify %s: slot %d contains %s but valToSlot=%d (ok=%v)",
					fn.Sym(), si, vid, mapped, ok)
			}

			valT := spilledValueType(pkg, fn, plan, vid)
			isOverAligned := vid != plan.deferStateVal && valT.Valid() && valT.Align() > CFrameMaxAlign
			valHasPtr := isOverAligned || typeHasFramePtrs(valT, uintptrEscapes)
			if sl.hasPtr != valHasPtr {
				return fmt.Errorf("coro root verify %s: slot %d (hasPtr=%v) aliased with value %s (hasPtr=%v, type=%s)",
					fn.Sym(), si, sl.hasPtr, vid, valHasPtr, valT)
			}
			if sl.hasPtr {
				relWords := slotRelativePtrWords(valT, ws, uintptrEscapes, plan.slotCast[si], isOverAligned)
				if vi == 0 {
					refRelWords = relWords
				} else if !slices.Equal(refRelWords, relWords) {
					return fmt.Errorf("coro root verify %s: pointer slot %d aliases incompatible pointer layouts for %s (%v vs %v)",
						fn.Sym(), si, vid, relWords, refRelWords)
				}
				for _, rw := range relWords {
					absW := sl.Offset/ws + rw
					if absW*ws >= fl.PtrData || !fl.HasPtrAtWord(int(absW)) {
						return fmt.Errorf("coro root verify %s: value %s pointer word %d (slot %d off=%d) missing from PtrData=%d/PtrBitmap",
							fn.Sym(), vid, absW, si, sl.Offset, fl.PtrData)
					}
				}
			}
		}
	}
	for vid, si := range plan.valToSlot {
		if si < 0 || si >= len(fl.Slots) {
			return fmt.Errorf("coro root verify %s: valToSlot[%s]=%d out of range [0,%d)",
				fn.Sym(), vid, si, len(fl.Slots))
		}
		if got, ok := slotMember[vid]; !ok || got != si {
			return fmt.Errorf("coro root verify %s: valToSlot[%s]=%d missing from slot.Values",
				fn.Sym(), vid, si)
		}
	}

	// 2. Independently recompute live tracked values across every suspend site.
	isTracked := func(vid ssa.ValueID) bool {
		return isSpillTrackedValue(fn, vid, plan.uncondRemat)
	}
	rpo := plan.dt.RPO()
	postBlocks := computePostSuspendBlocks(fn, plan.sites, plan.reachable)
	lv := buildPostSuspendLiveness(fn, rpo, plan.sites, plan.sitesByBlock, postBlocks, isTracked)

	for si := range plan.sites {
		site := &fl.Sites[si]
		sInfo := &plan.sites[si]

		liveSet := make(map[ssa.ValueID]bool, len(site.LiveAcross))
		usedSlots := make(map[int]ssa.ValueID, len(site.LiveAcross))
		for _, vid := range site.LiveAcross {
			liveSet[vid] = true
			slotIdx, ok := plan.valToSlot[vid]
			if !ok {
				return fmt.Errorf("coro root verify %s: site %d live value %s has no frame slot",
					fn.Sym(), si, vid)
			}
			if prevV, clash := usedSlots[slotIdx]; clash && prevV != vid {
				return fmt.Errorf("coro root verify %s: site %d co-live values %s and %s collide on slot %d",
					fn.Sym(), si, prevV, vid, slotIdx)
			}
			usedSlots[slotIdx] = vid
		}

		// Ensure no live pointer slot at site si is cleared by DeadPtrSlot.
		for _, deadIdx := range site.DeadPtrSlot {
			di := int(deadIdx)
			if di < 0 || di >= len(fl.Slots) {
				return fmt.Errorf("coro root verify %s: site %d DeadPtrSlot %d out of range",
					fn.Sym(), si, di)
			}
			if !fl.Slots[di].hasPtr {
				return fmt.Errorf("coro root verify %s: site %d DeadPtrSlot %d targets scalar slot",
					fn.Sym(), si, di)
			}
			if liveV, clash := usedSlots[di]; clash {
				return fmt.Errorf("coro root verify %s: site %d DeadPtrSlot %d zeroes live pointer value %s",
					fn.Sym(), si, di, liveV)
			}
		}

		rematSet := make(map[ssa.ValueID]bool, len(sInfo.rematValues))
		for _, rv := range sInfo.rematValues {
			rematSet[rv] = true
		}

		// Verify every tracked pointer value live across site si is either rooted
		// in a valid GC pointer slot of F$frame or rematerialized strictly from
		// values rooted across site si.
		indLive := computeLiveAfterSite(fn, lv, sInfo, isTracked)
		for u := indLive.Next(0); u >= 0; u = indLive.Next(u + 1) {
			vid := ssa.ValueID(u)
			valT := spilledValueType(pkg, fn, plan, vid)
			if !typeHasFramePtrs(valT, uintptrEscapes) && !(vid != plan.deferStateVal && valT.Align() > CFrameMaxAlign) {
				continue
			}
			if err := verifyLivePtrRootedAtSite(pkg, fn, plan, si, vid, liveSet, rematSet, 0); err != nil {
				return err
			}
		}
	}

	// 3. Verify dstack anchor rooting across all dominated suspend sites.
	if plan.dstackAnchorVal != ssa.NoValue {
		if !fl.hasDStackAnchor {
			return fmt.Errorf("coro root verify %s: dstackAnchorVal %s missing layout.hasDStackAnchor",
				fn.Sym(), plan.dstackAnchorVal)
		}
		anchorSlot, ok := plan.valToSlot[plan.dstackAnchorVal]
		if !ok {
			return fmt.Errorf("coro root verify %s: dstackAnchorVal %s has no frame slot",
				fn.Sym(), plan.dstackAnchorVal)
		}
		if fl.Slots[anchorSlot].Offset != fl.dstackAnchorOffset {
			return fmt.Errorf("coro root verify %s: dstackAnchorOffset=%d != slot[%d].Offset=%d",
				fn.Sym(), fl.dstackAnchorOffset, anchorSlot, fl.Slots[anchorSlot].Offset)
		}
		anchorBlk := fn.Value(plan.dstackAnchorVal).BlockID()
		for si := range plan.sites {
			if plan.dt.Dominates(anchorBlk, plan.sites[si].block) {
				if !slices.Contains(fl.Sites[si].LiveAcross, plan.dstackAnchorVal) {
					return fmt.Errorf("coro root verify %s: dstackAnchorVal %s dropped at dominated suspend site %d",
						fn.Sym(), plan.dstackAnchorVal, si)
				}
			}
		}
	}
	return nil
}

func spilledValueType(pkg *goir.Package, fn goir.Func, plan *funcPlan, vid ssa.ValueID) goir.Type {
	if pkg != nil && plan.deferStateInline && vid == plan.deferStateVal && plan.deferStateTID != 0 {
		if t := pkg.Type(plan.deferStateTID); t.Valid() {
			return t
		}
	}
	return fn.Value(vid).Type()
}

func slotRelativePtrWords(t goir.Type, ws int64, uintptrEscapes bool, cast slotCastMode, overAligned bool) []int64 {
	if overAligned || cast == slotCastHeapBox || (cast == slotCastValueConvert && isSingleWordGCPtr(t, ws)) {
		return []int64{0}
	}
	var words []int64
	visitFramePtrWords(t, 0, ws, uintptrEscapes, func(w int64) {
		words = append(words, w)
	})
	slices.Sort(words)
	return slices.Compact(words)
}

func verifyLivePtrRootedAtSite(
	pkg *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	si int,
	vid ssa.ValueID,
	liveSet map[ssa.ValueID]bool,
	rematSet map[ssa.ValueID]bool,
	depth int,
) error {
	if depth > 16 {
		return fmt.Errorf("coro root verify %s: site %d cyclic remat chain at %s", fn.Sym(), si, vid)
	}
	if plan.uncondRemat[vid] {
		return nil
	}
	valT := spilledValueType(pkg, fn, plan, vid)
	needPtr := typeHasFramePtrs(valT, fn.HasUintptrEscapes()) || (vid != plan.deferStateVal && valT.Valid() && valT.Align() > CFrameMaxAlign)
	if liveSet[vid] {
		slotIdx, ok := plan.valToSlot[vid]
		if !ok {
			return fmt.Errorf("coro root verify %s: site %d live value %s missing valToSlot entry", fn.Sym(), si, vid)
		}
		if needPtr && !plan.layout.Slots[slotIdx].hasPtr {
			return fmt.Errorf("coro root verify %s: site %d live ptr %s mapped to scalar slot %d", fn.Sym(), si, vid, slotIdx)
		}
		return nil
	}
	if rematSet[vid] {
		v := fn.Value(vid)
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if !isSpillTrackedValue(fn, arg, plan.uncondRemat) {
				continue
			}
			if err := verifyLivePtrRootedAtSite(pkg, fn, plan, si, arg, liveSet, rematSet, depth+1); err != nil {
				return fmt.Errorf("coro root verify %s: site %d remat ptr %s has unrooted input %s: %w",
					fn.Sym(), si, vid, arg, err)
			}
		}
		return nil
	}
	return fmt.Errorf("coro root verify %s: site %d live pointer %s (%s) dropped (neither in F$frame nor rematerializable)",
		fn.Sym(), si, vid, fn.Value(vid).Type())
}

// VerifyLoweredCoroRoots verifies post-lowering GC root and suspension
// invariants for a lowered coroutine function in work (supporting both dual-body
// F + F$resume and single-body F + F$sb$resume lowering, plus dstack rooting).
func VerifyLoweredCoroRoots(work *goir.Package, origSym string, layout *FrameLayout) error {
	if work == nil || layout == nil {
		return fmt.Errorf("coro post-verify %s: nil work or layout", origSym)
	}
	origFn := work.Func(origSym)
	if !origFn.Valid() || !origFn.IsDefined() {
		return fmt.Errorf("coro post-verify %s: missing lowered origin function", origSym)
	}
	resFn := work.Func(layout.ResumeSym())
	if !resFn.Valid() || !resFn.IsDefined() {
		return fmt.Errorf("coro post-verify %s: missing lowered resume function %s", origSym, layout.ResumeSym())
	}

	meta, ok := work.CoroFrameMeta(origSym)
	if !ok {
		return fmt.Errorf("coro post-verify %s: missing CoroFrameMeta", origSym)
	}
	if meta.PtrData != layout.PtrData || meta.Size != layout.Size || meta.FrameTypeID != layout.FrameTypeID() ||
		meta.HasDStackAnchor != layout.hasDStackAnchor || meta.DStackAnchorOffset != layout.dstackAnchorOffset {
		return fmt.Errorf("coro post-verify %s: CoroFrameMeta drifted from FrameLayout", origSym)
	}

	// Verify generated F$frame GoIR struct type matches layout PtrData & PtrBitmap.
	frameT := work.Type(layout.FrameTypeID())
	if !frameT.Valid() || frameT.Kind() != goir.TypeStruct {
		return fmt.Errorf("coro post-verify %s: invalid FrameTypeID %d", origSym, layout.FrameTypeID())
	}
	if frameT.NumFields() != 4+len(layout.Slots) {
		return fmt.Errorf("coro post-verify %s: F$frame fields=%d, want %d", origSym, frameT.NumFields(), 4+len(layout.Slots))
	}
	if frameT.Field(0).Offset != 0 || work.Type(frameT.Field(0).TypeID).Kind() != goir.TypeUnsafePtr {
		return fmt.Errorf("coro post-verify %s: F$frame field 0 must be Child unsafe.Pointer @0", origSym)
	}
	ws := layout.ABI.WordSize
	uintptrEscapes := origFn.HasUintptrEscapes()
	for i, sl := range layout.Slots {
		fd := frameT.Field(4 + i)
		ft := work.Type(fd.TypeID)
		if fd.Offset != sl.Offset {
			return fmt.Errorf("coro post-verify %s: F$frame field %d offset=%d != slot[%d].Offset=%d",
				origSym, 4+i, fd.Offset, i, sl.Offset)
		}
		if ft.Size() != sl.Size {
			return fmt.Errorf("coro post-verify %s: F$frame field %d size=%d != slot[%d].Size=%d",
				origSym, 4+i, ft.Size(), i, sl.Size)
		}
		hasPtr := typeHasFramePtrs(ft, uintptrEscapes)
		if hasPtr != sl.hasPtr {
			return fmt.Errorf("coro post-verify %s: F$frame field %d hasPtr=%v != slot[%d].hasPtr=%v",
				origSym, 4+i, hasPtr, i, sl.hasPtr)
		}
		if hasPtr {
			var badWord int64 = -1
			visitFramePtrWords(ft, fd.Offset, ws, uintptrEscapes, func(w int64) {
				if w*ws >= layout.PtrData || !layout.HasPtrAtWord(int(w)) {
					badWord = w
				}
			})
			if badWord >= 0 {
				return fmt.Errorf("coro post-verify %s: F$frame field %d pointer word %d missing from PtrData=%d/PtrBitmap",
					origSym, 4+i, badWord, layout.PtrData)
			}
		}
	}

	// Verify OpCoroSuspend ordering and single-body trampoline invariants.
	if err := verifySuspendPublishOrder(origFn, frameT.ID(), false); err != nil {
		return err
	}
	if !layout.IsSingleBody() {
		if err := verifySuspendPublishOrder(resFn, frameT.ID(), true); err != nil {
			return err
		}
	} else {
		if err := verifySingleBodyTrampoline(origSym, resFn); err != nil {
			return err
		}
	}
	return VerifyDStackFunc(work, origFn, layout)
}

func blockOrDomHasFieldStore(fn goir.Func, dt *ssa.DomTree, startBlk ssa.BlockID, match func(goir.Value) bool) bool {
	// Check startBlk, its immediate dominator chain (up to 4 hops), and all
	// immediate predecessors (covering shared merge suspend blocks like bRet in single_body).
	for cur, hop := startBlk, 0; cur != ssa.NoBlock && hop < 4; hop++ {
		b := fn.Block(cur)
		for vi := range b.NumValues() {
			if match(b.Value(vi)) {
				return true
			}
		}
		idom := dt.IDom(cur)
		if idom == cur {
			break
		}
		cur = idom
	}
	b := fn.Block(startBlk)
	if b.NumPreds() == 0 {
		return false
	}
	for pi := range b.NumPreds() {
		pb := fn.Block(b.Pred(pi))
		found := false
		for vi := range pb.NumValues() {
			if match(pb.Value(vi)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func verifySuspendPublishOrder(fn goir.Func, frameTID goir.TypeID, isResume bool) error {
	dt := fn.DomTree()
	isChildStore := func(v goir.Value) bool {
		if v.Op() != goir.OpStore || v.NumArgs() < 2 {
			return false
		}
		dst := v.Arg(0)
		if dst.Op() != goir.OpFieldAddr || dst.NumArgs() < 1 || dst.AuxInt() != 0 {
			return false
		}
		bt := dst.Arg(0).Type()
		return bt.Kind() == goir.TypePointer && bt.Elem().ID() == frameTID
	}
	var isTLSField1 func(v goir.Value, depth int) bool
	isTLSField1 = func(v goir.Value, depth int) bool {
		if depth > 4 || !v.Valid() {
			return false
		}
		if v.Op() == goir.OpFieldAddr && v.NumArgs() >= 1 && v.AuxInt() == 1 {
			bt := v.Arg(0).Type()
			return bt.Kind() == goir.TypePointer && bt.Elem().Name() == "runtime.tlsState"
		}
		if v.Op() == goir.OpPhi && v.NumArgs() > 0 {
			for ai := range v.NumArgs() {
				if !isTLSField1(v.Arg(ai), depth+1) {
					return false
				}
			}
			return true
		}
		return false
	}
	isSuspFrameStore := func(v goir.Value) bool {
		if v.Op() != goir.OpStore || v.NumArgs() < 2 {
			return false
		}
		return isTLSField1(v.Arg(0), 0)
	}

	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.BlockAt(bi)
		sawSusp := false
		for vi := range b.NumValues() {
			if b.Value(vi).Op() != goir.OpCoroSuspend {
				continue
			}
			sawSusp = true
			if !isResume && !blockOrDomHasFieldStore(fn, dt, bid, isSuspFrameStore) {
				return fmt.Errorf("coro post-verify %s %s: OpCoroSuspend emitted without tls.suspFrame store",
					fn.Sym(), bid)
			}
			if !blockOrDomHasFieldStore(fn, dt, bid, isChildStore) {
				return fmt.Errorf("coro post-verify %s %s: OpCoroSuspend missing frame.Child store",
					fn.Sym(), bid)
			}
		}
		if sawSusp && b.Kind() != goir.BlockRet {
			return fmt.Errorf("coro post-verify %s %s: OpCoroSuspend block must terminate with BlockRet, got %s",
				fn.Sym(), bid, b.Kind())
		}
	}
	return nil
}

func verifySingleBodyTrampoline(origSym string, resFn goir.Func) error {
	sawSetSusp := false
	sawCallOrig := false
	for bi := range resFn.NumBlocks() {
		b := resFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 {
				dst := v.Arg(0)
				if dst.Op() == goir.OpFieldAddr && dst.NumArgs() >= 1 && dst.AuxInt() == 1 {
					bt := dst.Arg(0).Type()
					if bt.Kind() == goir.TypePointer && bt.Elem().Name() == "runtime.tlsState" {
						sawSetSusp = true
					}
				}
			}
			if v.Op() == goir.OpCall && v.SymName() == origSym {
				sawCallOrig = true
			}
		}
	}
	if !sawSetSusp || !sawCallOrig {
		return fmt.Errorf("coro post-verify %s: single-body trampoline %s missing suspFrame handoff (%v) or origin call (%v)",
			origSym, resFn.Sym(), sawSetSusp, sawCallOrig)
	}
	return nil
}

// VerifyDStackFunc validates Per-G LIFO dstack push/pop dominance, FlagDStackSlot
// dominance, and coroutine dstack anchor metadata on fn.
func VerifyDStackFunc(work *goir.Package, fn goir.Func, layout *FrameLayout) error {
	if !fn.Valid() || !fn.IsDefined() {
		return nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil
	}
	pushBlk := ssa.NoBlock
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && (v.SymName() == SymRuntimeDStackPush || v.SymName() == SymRuntimeDStackPushOff) {
				pushBlk = bid
				break
			}
		}
		if pushBlk != ssa.NoBlock {
			break
		}
	}
	if pushBlk == ssa.NoBlock {
		// Ensure no dangling FlagDStackSlot exists without a dominating dstackPush.
		for _, bid := range rpo {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				if v := b.Value(vi); v.HasFlag(goir.FlagDStackSlot) {
					return fmt.Errorf("coro dstack verify %s: %s carries FlagDStackSlot without runtime.dstackPush",
						fn.Sym(), v.ID())
				}
			}
		}
		return nil
	}
	if layout != nil && !layout.hasDStackAnchor {
		return fmt.Errorf("coro dstack verify %s: function pushes dstack frame but FrameLayout.hasDStackAnchor is false",
			fn.Sym())
	}
	// In single-body lowered functions, the resume dispatch path reloads the
	// dstack anchor from F$frame instead of calling dstackPush, so pushBlk only
	// dominates the initial-entry half while dstackPop still runs on normal exits.
	if layout != nil && layout.IsSingleBody() {
		return nil
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		hasPop := false
		hasSusp := false
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.HasFlag(goir.FlagDStackSlot) && !dt.Dominates(pushBlk, bid) {
				return fmt.Errorf("coro dstack verify %s: FlagDStackSlot %s in %s not dominated by dstackPush in %s",
					fn.Sym(), v.ID(), bid, pushBlk)
			}
			if v.Op() == goir.OpCall && v.SymName() == SymRuntimeDStackPop {
				if !dt.Dominates(pushBlk, bid) {
					return fmt.Errorf("coro dstack verify %s: dstackPop in %s not dominated by dstackPush in %s",
						fn.Sym(), bid, pushBlk)
				}
				hasPop = true
			}
			if v.Op() == goir.OpCoroSuspend {
				hasSusp = true
			}
		}
		if b.Kind() == goir.BlockRet && dt.Dominates(pushBlk, bid) && !hasPop && !hasSusp {
			return fmt.Errorf("coro dstack verify %s: normal BlockRet %s dominated by dstackPush in %s missing dstackPop",
				fn.Sym(), bid, pushBlk)
		}
	}
	return nil
}

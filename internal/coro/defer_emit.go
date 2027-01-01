package coro

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildDeferStateLayout(
	work *goir.Package,
	fn goir.Func,
	h *coroHelpers,
	pushes []deferPushDesc,
	useDynList bool,
	embeddedLocals []deferEmbeddedLocal,
) *deferStateLayout {
	fnSym := fn.Sym()
	dl := &deferStateLayout{
		useDynList: useDynList,
		u64TID:     h.findOrAddBasic(goir.TypeUint64),
		pushes:     pushes,
	}
	if !useDynList {
		dl.nMaskWords = (len(pushes) + 63) / 64
		fields := make([]goir.FieldDesc, 0, dl.nMaskWords+len(pushes)*2+len(embeddedLocals))
		for w := range dl.nMaskWords {
			fields = append(fields, goir.FieldDesc{
				Name:   "mask" + strconv.Itoa(w),
				TypeID: dl.u64TID,
			})
		}
		embedFieldByPtr := make(map[ssa.ValueID]int, len(embeddedLocals))
		for i := range embeddedLocals {
			fidx := len(fields)
			embeddedLocals[i].fieldIdx = fidx
			embedFieldByPtr[embeddedLocals[i].ptrID] = fidx
			fields = append(fields, goir.FieldDesc{
				Name:   "loc" + strconv.Itoa(i),
				TypeID: embeddedLocals[i].elemTID,
			})
		}
		for i := range dl.pushes {
			dv := fn.Value(dl.pushes[i].val)
			for j, z := range dl.pushes[i].argZeroSized {
				if z {
					dl.pushes[i].argFields[j] = -1
					continue
				}
				if ef, ok := embedFieldByPtr[dv.ArgID(j)]; ok {
					dl.pushes[i].argFields[j] = -1
					dl.pushes[i].argEmbedFields[j] = ef
					continue
				}
				dl.pushes[i].argFields[j] = len(fields)
				fields = append(fields, goir.FieldDesc{
					Name:   fmt.Sprintf("a%d_%d", i, j),
					TypeID: dl.pushes[i].argTypes[j],
				})
			}
		}
		dl.stateTID = work.AddStructType(fnSym+"$deferState", fields)
		dl.statePtrTID = h.ptrTo(dl.stateTID)
		dl.stateNoScan = !work.Type(dl.stateTID).HasPointers()
		return dl
	}

	// Dynamic LIFO linked-list mode: common header {next, kind} plus per-site
	// node structs sharing the exact {next, kind} prefix.
	dl.hdrTID = work.AddStructType(fnSym+"$deferNodeHdr", []goir.FieldDesc{
		{Name: "next", TypeID: h.uptrTID},
		{Name: "kind", TypeID: h.i32TID},
	})
	dl.hdrPtrTID = h.ptrTo(dl.hdrTID)
	dl.nodeTIDs = make([]goir.TypeID, len(pushes))
	dl.nodePtrTIDs = make([]goir.TypeID, len(pushes))
	for i := range dl.pushes {
		fields := make([]goir.FieldDesc, 0, 2+len(dl.pushes[i].argTypes))
		fields = append(fields,
			goir.FieldDesc{Name: "next", TypeID: h.uptrTID},
			goir.FieldDesc{Name: "kind", TypeID: h.i32TID},
		)
		for j, z := range dl.pushes[i].argZeroSized {
			if z {
				dl.pushes[i].argFields[j] = -1
				continue
			}
			dl.pushes[i].argFields[j] = len(fields)
			fields = append(fields, goir.FieldDesc{
				Name:   "a" + strconv.Itoa(j),
				TypeID: dl.pushes[i].argTypes[j],
			})
		}
		dl.nodeTIDs[i] = work.AddStructType(fmt.Sprintf("%s$deferNode$%d", fnSym, i), fields)
		dl.nodePtrTIDs[i] = h.ptrTo(dl.nodeTIDs[i])
	}
	dl.stateTID = work.AddStructType(fnSym+"$deferState", []goir.FieldDesc{
		{Name: "head", TypeID: h.uptrTID},
	})
	dl.statePtrTID = h.ptrTo(dl.stateTID)
	dl.stateNoScan = false
	return dl
}

func buildDeferUnwindFunc(
	work *goir.Package,
	fn goir.Func,
	h *coroHelpers,
	dl *deferStateLayout,
	unwindSym string,
) goir.SymID {
	sigTID := work.AddFuncType([]goir.TypeID{dl.statePtrTID}, nil, 0, false)
	symUnwind := h.internSym(unwindSym)

	ufb := work.NewFuncBuilder(unwindSym, sigTID)
	ufb.SetPolicy((fn.Policy() &^ goir.PolicyExported) | goir.PolicyNoInline | goir.PolicyWrapper)
	b0 := ufb.AddBlock()
	curMem := ufb.InitMem()
	stParam := ufb.Param(0)

	// Protect against nested panics inside an inner deferred call by re-entering
	// unwindSym on unwind; every call pops its defer state first, so recursion
	// depth is strictly bounded by remaining active defers.
	if dl.useDynList || len(dl.pushes) > 1 {
		_, mPush := ufb.Block(b0).AddMemOp(goir.OpDeferPush, curMem, 0, symUnwind, 0, nil, stParam)
		curMem = mPush.ID()
	}

	endBlk, _ := emitDeferDrainFromState(work, ufb, h, dl, b0, curMem, stParam, goir.SrcLoc{}, 0, nil)
	ufb.SetBlock(endBlk, goir.Ret())
	if work.Func(unwindSym).Valid() {
		work.ReplaceFunc(ufb)
	} else {
		work.AddFunc(ufb)
	}
	return symUnwind
}

func emitDeferPushToState(
	fb *goir.FuncBuilder,
	h *coroHelpers,
	dl *deferStateLayout,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	stVal ssa.ValueID,
	d deferPushDesc,
	argIDs []ssa.ValueID,
) ssa.ValueID {
	b := fb.Block(blk)
	if !dl.useDynList {
		// Store args BEFORE setting the active bit so unwind never sees a set bit
		// with uninitialized argument slots.
		for j, fidx := range d.argFields {
			if fidx < 0 {
				continue
			}
			fp := b.AddOp(goir.OpFieldAddr, h.ptrTo(d.argTypes[j]), ssa.NoValue, int64(fidx), 0, 0, stVal).ID()
			_, mNext := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, fp, argIDs[j])
			curMem = mNext.ID()
		}
		w := d.idx / 64
		bit := uint64(1) << (uint(d.idx) % 64)
		maskPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(dl.u64TID), ssa.NoValue, int64(w), 0, 0, stVal).ID()
		maskRes, mLoad := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{dl.u64TID}, maskPtr)
		bitConst := fb.AddConstInt(blk, dl.u64TID, int64(bit))
		nextMask := b.AddOp(goir.OpOr, dl.u64TID, ssa.NoValue, 0, 0, 0, maskRes[0].ID(), bitConst).ID()
		_, mStore := b.AddMemOp(goir.OpStore, mLoad.ID(), 0, 0, 0, nil, maskPtr, nextMask)
		return mStore.ID()
	}

	// Dynamic LIFO linked-list push: allocate per-site node, populate fields, link at head.
	nodeRes, mAlloc := b.AddMemOp(goir.OpHeapAlloc, curMem, 0, 0, dl.nodeTIDs[d.idx], []goir.TypeID{dl.nodePtrTIDs[d.idx]})
	curMem = mAlloc.ID()
	nodePtr := nodeRes[0].ID()

	headPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, stVal).ID()
	oldHeadRes, mLoad := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{h.uptrTID}, headPtr)
	curMem = mLoad.ID()

	nextField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, nodePtr).ID()
	_, mNext := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, nextField, oldHeadRes[0].ID())
	curMem = mNext.ID()

	kindField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 1, 0, 0, nodePtr).ID()
	kindConst := fb.AddConstInt(blk, h.i32TID, int64(d.idx))
	_, mKind := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, kindField, kindConst)
	curMem = mKind.ID()

	for j, fidx := range d.argFields {
		if fidx < 0 {
			continue
		}
		fp := b.AddOp(goir.OpFieldAddr, h.ptrTo(d.argTypes[j]), ssa.NoValue, int64(fidx), 0, 0, nodePtr).ID()
		_, mArg := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, fp, argIDs[j])
		curMem = mArg.ID()
	}

	nodeRaw := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, nodePtr).ID()
	_, mHead := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, headPtr, nodeRaw)
	return mHead.ID()
}

// emitDeferDisarmInState clears the static bitmask bits encoded in clearBits
// from $deferState.mask0 before entering a devirtualized local recover handler.
func emitDeferDisarmInState(
	fb *goir.FuncBuilder,
	h *coroHelpers,
	dl *deferStateLayout,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	stVal ssa.ValueID,
	clearBits int64,
) ssa.ValueID {
	if dl.useDynList || dl.nMaskWords == 0 {
		return curMem
	}
	b := fb.Block(blk)
	maskPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(dl.u64TID), ssa.NoValue, 0, 0, 0, stVal).ID()
	maskRes, mLoad := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{dl.u64TID}, maskPtr)
	keepConst := fb.AddConstInt(blk, dl.u64TID, ^clearBits)
	nextMask := b.AddOp(goir.OpAnd, dl.u64TID, ssa.NoValue, 0, 0, 0, maskRes[0].ID(), keepConst).ID()
	_, mStore := b.AddMemOp(goir.OpStore, mLoad.ID(), 0, 0, 0, nil, maskPtr, nextMask)
	return mStore.ID()
}

func emitDeferDrainFromState(
	work *goir.Package,
	fb *goir.FuncBuilder,
	h *coroHelpers,
	dl *deferStateLayout,
	curBlk ssa.BlockID,
	curMem ssa.ValueID,
	stVal ssa.ValueID,
	runLoc goir.SrcLoc,
	runInl int32,
	canReach func(deferPushDesc) bool,
) (ssa.BlockID, ssa.ValueID) {
	if !dl.useDynList {
		for i := len(dl.pushes) - 1; i >= 0; i-- {
			d := dl.pushes[i]
			if canReach != nil && !canReach(d) {
				continue
			}
			w := d.idx / 64
			bit := uint64(1) << (uint(d.idx) % 64)
			maskPtr := fb.Block(curBlk).AddOp(goir.OpFieldAddr, h.ptrTo(dl.u64TID), ssa.NoValue, int64(w), 0, 0, stVal).ID()
			maskRes, mLoad := fb.Block(curBlk).AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{dl.u64TID}, maskPtr)
			curMem = mLoad.ID()
			maskVal := maskRes[0].ID()

			bitConst := fb.AddConstInt(curBlk, dl.u64TID, int64(bit))
			zero64 := fb.AddConstInt(curBlk, dl.u64TID, 0)
			masked := fb.Block(curBlk).AddOp(goir.OpAnd, dl.u64TID, ssa.NoValue, 0, 0, 0, maskVal, bitConst).ID()
			active := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, masked, zero64).ID()

			bRun := fb.AddBlock()
			bNext := fb.AddBlock()
			fb.SetBlock(curBlk, goir.If(active, bRun, bNext))

			// Pop-before-call: clear active bit BEFORE calling d so neither
			// suspension nor panic/unwind can ever replay this defer.
			clearConst := fb.AddConstInt(bRun, dl.u64TID, ^int64(bit))
			clearedMask := fb.Block(bRun).AddOp(goir.OpAnd, dl.u64TID, ssa.NoValue, 0, 0, 0, maskVal, clearConst).ID()
			_, mClear := fb.Block(bRun).AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, maskPtr, clearedMask)
			mRun := mClear.ID()

			callArgs := make([]ssa.ValueID, len(d.argTypes))
			for j, atid := range d.argTypes {
				if j < len(d.argEmbedFields) && d.argEmbedFields[j] >= 0 {
					callArgs[j] = fb.Block(bRun).AddOp(goir.OpFieldAddr, atid, ssa.NoValue, int64(d.argEmbedFields[j]), 0, 0, stVal).ID()
					continue
				}
				if d.argFields[j] < 0 {
					callArgs[j] = emitTypedZero(work, fb, bRun, atid)
					continue
				}
				fp := fb.Block(bRun).AddOp(goir.OpFieldAddr, h.ptrTo(atid), ssa.NoValue, int64(d.argFields[j]), 0, 0, stVal).ID()
				argRes, mArg := fb.Block(bRun).AddMemOp(goir.OpLoad, mRun, 0, 0, 0, []goir.TypeID{atid}, fp)
				mRun = mArg.ID()
				callArgs[j] = argRes[0].ID()
				if work.Type(atid).HasPointers() {
					z := emitTypedZero(work, fb, bRun, atid)
					_, mZero := fb.Block(bRun).AddMemOp(goir.OpStore, mRun, 0, 0, 0, nil, fp, z)
					mRun = mZero.ID()
				}
			}
			mRun = emitDeferredCall(fb, bRun, mRun, d, callArgs, runLoc, runInl)
			fb.SetBlock(bRun, goir.Plain(bNext))

			curMem = fb.AddPhi(bNext, h.memTID, curMem, mRun)
			curBlk = bNext
		}
		return curBlk, curMem
	}

	// Dynamic LIFO linked-list drain loop.
	var activePushes []deferPushDesc
	for _, d := range dl.pushes {
		if canReach == nil || canReach(d) {
			activePushes = append(activePushes, d)
		}
	}
	if len(activePushes) == 0 {
		return curBlk, curMem
	}

	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bDone := fb.AddBlock()
	bUnreach := fb.AddBlock()

	fb.SetBlock(curBlk, goir.Plain(bHdr))

	mHdrPhi := fb.AddPhi(bHdr, h.memTID, curMem)
	headPtr := fb.Block(bHdr).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, stVal).ID()
	curRes, mLoadHead := fb.Block(bHdr).AddMemOp(goir.OpLoad, mHdrPhi, 0, 0, 0, []goir.TypeID{h.uptrTID}, headPtr)
	mHdr := mLoadHead.ID()
	curNodeRaw := curRes[0].ID()
	nilUptr := fb.AddConstNil(bHdr, h.uptrTID)
	hasNode := fb.Block(bHdr).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, curNodeRaw, nilUptr).ID()
	fb.SetBlock(bHdr, goir.If(hasNode, bBody, bDone))

	// Pop node from st.head BEFORE dispatching to the deferred call.
	hdrPtr := fb.Block(bBody).AddOp(goir.OpConvert, dl.hdrPtrTID, ssa.NoValue, 0, 0, dl.hdrPtrTID, curNodeRaw).ID()
	nextPtr := fb.Block(bBody).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, hdrPtr).ID()
	nextRes, mLoadNext := fb.Block(bBody).AddMemOp(goir.OpLoad, mHdr, 0, 0, 0, []goir.TypeID{h.uptrTID}, nextPtr)
	_, mPop := fb.Block(bBody).AddMemOp(goir.OpStore, mLoadNext.ID(), 0, 0, 0, nil, headPtr, nextRes[0].ID())
	kindPtr := fb.Block(bBody).AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 1, 0, 0, hdrPtr).ID()
	kindRes, mLoadKind := fb.Block(bBody).AddMemOp(goir.OpLoad, mPop.ID(), 0, 0, 0, []goir.TypeID{h.i32TID}, kindPtr)
	mBody := mLoadKind.ID()

	swCases := make([]goir.SwitchCase, len(activePushes))
	caseBlks := make([]ssa.BlockID, len(activePushes))
	for i, d := range activePushes {
		bCase := fb.AddBlock()
		caseBlks[i] = bCase
		swCases[i] = goir.SwitchCase{
			Value:  int64(d.idx),
			Target: bCase,
		}
	}
	fb.SetBlock(bBody, goir.Switch(kindRes[0].ID(), bUnreach, swCases...))
	fb.SetBlock(bUnreach, goir.Unreachable())

	for i, d := range activePushes {
		bCase := caseBlks[i]
		mCase := mBody
		hasNonZeroArg := false
		for _, fidx := range d.argFields {
			if fidx >= 0 {
				hasNonZeroArg = true
				break
			}
		}
		var typedNode ssa.ValueID
		if hasNonZeroArg {
			typedNode = fb.Block(bCase).AddOp(goir.OpConvert, dl.nodePtrTIDs[d.idx], ssa.NoValue, 0, 0, dl.nodePtrTIDs[d.idx], curNodeRaw).ID()
		}
		callArgs := make([]ssa.ValueID, len(d.argTypes))
		for j, atid := range d.argTypes {
			if d.argFields[j] < 0 {
				callArgs[j] = emitTypedZero(work, fb, bCase, atid)
				continue
			}
			fp := fb.Block(bCase).AddOp(goir.OpFieldAddr, h.ptrTo(atid), ssa.NoValue, int64(d.argFields[j]), 0, 0, typedNode).ID()
			argRes, mArg := fb.Block(bCase).AddMemOp(goir.OpLoad, mCase, 0, 0, 0, []goir.TypeID{atid}, fp)
			mCase = mArg.ID()
			callArgs[j] = argRes[0].ID()
		}
		mCase = emitDeferredCall(fb, bCase, mCase, d, callArgs, runLoc, runInl)
		fb.SetBlock(bCase, goir.Plain(bHdr, goir.PhiIncoming{Phi: mHdrPhi, Value: mCase}))
	}

	return bDone, mHdr
}

func emitDeferredCall(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	d deferPushDesc,
	callArgs []ssa.ValueID,
	loc goir.SrcLoc,
	inlSite int32,
) ssa.ValueID {
	var res []goir.Value
	var mAfter goir.Value
	if d.symName == "" || d.isClosureCall {
		res, mAfter = fb.Block(blk).AddMemOp(goir.OpCallIndirect, curMem, 0, 0, 0, d.resTypes, callArgs...)
	} else {
		res, mAfter = fb.Block(blk).AddCall(curMem, d.sym, d.resTypes, callArgs...)
	}
	if loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 || inlSite != 0 {
		if len(res) > 0 {
			op := res[0].Arg(0)
			op.SetLoc(loc)
			op.SetInlSite(inlSite)
			for _, r := range res {
				r.SetLoc(loc)
				r.SetInlSite(inlSite)
			}
		}
		mAfter.SetLoc(loc)
		mAfter.SetInlSite(inlSite)
	}
	return mAfter.ID()
}

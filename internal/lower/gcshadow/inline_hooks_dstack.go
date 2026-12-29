package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isInlineableDStackHookCall(v *lir.Value, wordSize int64) bool {
	if wordSize != 8 {
		return false
	}
	switch v.AuxSym {
	case "runtime.dstackPush":
		return v.Type().Kind() == lir.PhysPtr && v.NumArgs() == 2 &&
			v.Arg(0).Type().Kind() == lir.PhysI64 &&
			v.Arg(1).Type().Kind() == lir.PhysI64
	case "runtime.dstackPop":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 1 &&
			v.Arg(0).Type().Kind() == lir.PhysPtr
	}
	return false
}

func ensureExternGlobal(cgu *lir.CGU, sym string, typ lir.TypeID, tlsModel lir.TLSModel) {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return
		}
	}
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        sym,
		TypeID:     typ,
		Linkage:    lir.LinkExternal,
		TLSModel:   tlsModel,
		ExternDecl: true,
	})
}

func ensureExternDeclFunc(cgu *lir.CGU, spec lir.FuncSpec) {
	if cgu.Func(spec.Sym) != nil {
		return
	}
	cgu.AddFunc(spec)
}

func attachDStackInlineHook(
	cgu *lir.CGU,
	sym string,
	getOrAddHookFunc func(lir.FuncSpec) *lir.Func,
	tlsLayout gc.TLSLayout,
	voidT, ptrT, i1T, i8T, i32T, wordT lir.TypeID,
) bool {
	if cgu.AddrSize != 8 {
		return false
	}
	switch sym {
	case "runtime.dstackPop":
		ensureExternDeclFunc(cgu, lir.FuncSpec{
			Sym:     "runtime.dstackPopSlow",
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
			Attr:    lir.AttrNoUnwind | lir.AttrCold,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
		})
		fn := getOrAddHookFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkAvailableExternally,
			Vis:     lir.VisDefault,
			Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
		})
		b0 := fn.AddBlock()
		bChk := fn.AddBlock()
		bFast := fn.AddBlock()
		bSlow := fn.AddBlock()
		bRet := fn.AddBlock()

		frame := fn.AddValue(b0, lir.OpParam, ptrT, 0, "frame")
		nullP := fn.AddValue(b0, lir.OpConstNull, ptrT, 0, "")
		isNull := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpEQ, "", frame, nullP)
		cFalse := fn.AddValue(b0, lir.OpConstInt, i1T, 0, "")
		unlikelyNull := fn.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", isNull, cFalse)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{unlikelyNull}, []ssa.BlockID{bRet, bChk})

		markPtr := fn.AddValue(bChk, lir.OpFieldPtr, ptrT, gc.DStackFrameChunkMarkOffset, "", frame)
		mark := fn.AddValue(bChk, lir.OpLoad, i32T, 4, "", markPtr)
		z32 := fn.AddValue(bChk, lir.OpConstInt, i32T, 0, "")
		isSlow := fn.AddValue(bChk, lir.OpICmp, i1T, lir.ICmpNE, "", mark, z32)
		cFalse2 := fn.AddValue(bChk, lir.OpConstInt, i1T, 0, "")
		unlikelySlow := fn.AddValue(bChk, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", isSlow, cFalse2)
		fn.SetBlock(bChk, lir.BlockIf, []ssa.ValueID{unlikelySlow}, []ssa.BlockID{bSlow, bFast})

		prevPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackFramePrevOffset, "", frame)
		prev := fn.AddValue(bFast, lir.OpLoad, ptrT, 8, "", prevPtr)
		ownerPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackFrameOwnerOffset, "", frame)
		owner := fn.AddValue(bFast, lir.OpLoad, ptrT, 8, "", ownerPtr)
		topPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackChunkTopOffset, "", owner)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", topPtr, prev)
		spPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackChunkSPOffset, "", owner)
		frameAddr := fn.AddValue(bFast, lir.OpPtrToInt, wordT, 0, "", frame)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", spPtr, frameAddr)
		fn.SetBlock(bFast, lir.BlockPlain, nil, []ssa.BlockID{bRet})

		slow := fn.AddValue(bSlow, lir.OpCall, voidT, 0, "runtime.dstackPopSlow", frame)
		fn.Value(slow).AddFlags(lir.FlagTail | lir.FlagNoUnwind | lir.FlagCold)
		fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bRet})

		fn.SetBlock(bRet, lir.BlockRet, nil, nil)
		return true

	case "runtime.dstackPush":
		ensureExternGlobal(cgu, "runtime.gcDStackMain", ptrT, lir.TLSNone)
		ensureExternDeclFunc(cgu, lir.FuncSpec{
			Sym:     "runtime.dstackPushSlow",
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
			Attr:    lir.AttrNoUnwind | lir.AttrCold,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: wordT}, {TypeID: wordT}},
				Results: []lir.TypeID{ptrT},
			},
		})
		fn := getOrAddHookFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkAvailableExternally,
			Vis:     lir.VisDefault,
			Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: wordT}, {TypeID: wordT}},
				Results: []lir.TypeID{ptrT},
			},
		})
		b0 := fn.AddBlock()
		bHasG := fn.AddBlock()
		bNormal := fn.AddBlock()
		bChkMain := fn.AddBlock()
		bMain := fn.AddBlock()
		bHaveCh := fn.AddBlock()
		bCheckCap := fn.AddBlock()
		bFast := fn.AddBlock()
		bSlow := fn.AddBlock()
		bRet := fn.AddBlock()

		payBytes := fn.AddValue(b0, lir.OpParam, wordT, 0, "payloadBytes")
		bitmap := fn.AddValue(b0, lir.OpParam, wordT, 1, "bitmap")
		tlsAddr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
		curGPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, tlsLayout.CurGOffset, "", tlsAddr)
		gp := fn.AddValue(b0, lir.OpLoad, ptrT, 8, "", curGPtr)
		nullP := fn.AddValue(b0, lir.OpConstNull, ptrT, 0, "")
		hasG := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpNE, "", gp, nullP)
		cTrue := fn.AddValue(b0, lir.OpConstInt, i1T, 1, "")
		likelyG := fn.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", hasG, cTrue)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{likelyG}, []ssa.BlockID{bHasG, bSlow})

		rolePtr := fn.AddValue(bHasG, lir.OpFieldPtr, ptrT, gc.DStackGRoleOffset, "", gp)
		role := fn.AddValue(bHasG, lir.OpLoad, i8T, 1, "", rolePtr)
		isCoroPtr := fn.AddValue(bHasG, lir.OpFieldPtr, ptrT, gc.DStackGIsCoroOffset, "", gp)
		isCoro := fn.AddValue(bHasG, lir.OpLoad, i8T, 1, "", isCoroPtr)
		comb := fn.AddValue(bHasG, lir.OpOr, i8T, 0, "", role, isCoro)
		z8 := fn.AddValue(bHasG, lir.OpConstInt, i8T, 0, "")
		isNormal := fn.AddValue(bHasG, lir.OpICmp, i1T, lir.ICmpEQ, "", comb, z8)
		fn.SetBlock(bHasG, lir.BlockIf, []ssa.ValueID{isNormal}, []ssa.BlockID{bNormal, bChkMain})

		normSlot := fn.AddValue(bNormal, lir.OpFieldPtr, ptrT, gc.DStackGAllocNormalSlot, "", gp)
		chNorm := fn.AddValue(bNormal, lir.OpLoad, ptrT, 8, "", normSlot)
		fn.SetBlock(bNormal, lir.BlockPlain, nil, []ssa.BlockID{bHaveCh})

		one8 := fn.AddValue(bChkMain, lir.OpConstInt, i8T, 1, "")
		isMain := fn.AddValue(bChkMain, lir.OpICmp, i1T, lir.ICmpEQ, "", role, one8)
		fn.SetBlock(bChkMain, lir.BlockIf, []ssa.ValueID{isMain}, []ssa.BlockID{bMain, bSlow})

		mainAddr := fn.AddValue(bMain, lir.OpSymAddr, ptrT, 0, "runtime.gcDStackMain")
		chMain := fn.AddValue(bMain, lir.OpLoad, ptrT, 8, "", mainAddr)
		fn.SetBlock(bMain, lir.BlockPlain, nil, []ssa.BlockID{bHaveCh})

		ch := fn.AddValue(bHaveCh, lir.OpPhi, ptrT, 0, "", chNorm, chMain)
		hasCh := fn.AddValue(bHaveCh, lir.OpICmp, i1T, lir.ICmpNE, "", ch, nullP)
		cTrue2 := fn.AddValue(bHaveCh, lir.OpConstInt, i1T, 1, "")
		likelyCh := fn.AddValue(bHaveCh, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", hasCh, cTrue2)
		fn.SetBlock(bHaveCh, lir.BlockIf, []ssa.ValueID{likelyCh}, []ssa.BlockID{bCheckCap, bSlow})

		c7 := fn.AddValue(bCheckCap, lir.OpConstInt, wordT, 7, "")
		m7 := fn.AddValue(bCheckCap, lir.OpConstInt, wordT, ^int64(7), "")
		payAdd := fn.AddValue(bCheckCap, lir.OpIAdd, wordT, 0, "", payBytes, c7)
		payAligned := fn.AddValue(bCheckCap, lir.OpAnd, wordT, 0, "", payAdd, m7)
		cHdrPlus15 := fn.AddValue(bCheckCap, lir.OpConstInt, wordT, gc.DStackFrameHeaderSize+15, "")
		m15 := fn.AddValue(bCheckCap, lir.OpConstInt, wordT, ^int64(15), "")
		totAdd := fn.AddValue(bCheckCap, lir.OpIAdd, wordT, 0, "", payAligned, cHdrPlus15)
		totalAligned := fn.AddValue(bCheckCap, lir.OpAnd, wordT, 0, "", totAdd, m15)

		spPtr := fn.AddValue(bCheckCap, lir.OpFieldPtr, ptrT, gc.DStackChunkSPOffset, "", ch)
		sp := fn.AddValue(bCheckCap, lir.OpLoad, wordT, 8, "", spPtr)
		endPtr := fn.AddValue(bCheckCap, lir.OpFieldPtr, ptrT, gc.DStackChunkEndOffset, "", ch)
		end := fn.AddValue(bCheckCap, lir.OpLoad, wordT, 8, "", endPtr)
		avail := fn.AddValue(bCheckCap, lir.OpISub, wordT, 0, "", end, sp)
		fits := fn.AddValue(bCheckCap, lir.OpICmp, i1T, lir.ICmpUGE, "", avail, totalAligned)
		cTrue3 := fn.AddValue(bCheckCap, lir.OpConstInt, i1T, 1, "")
		likelyFits := fn.AddValue(bCheckCap, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", fits, cTrue3)
		fn.SetBlock(bCheckCap, lir.BlockIf, []ssa.ValueID{likelyFits}, []ssa.BlockID{bFast, bSlow})

		frame := fn.AddValue(bFast, lir.OpIntToPtr, ptrT, 0, "", sp)
		topPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackChunkTopOffset, "", ch)
		oldTop := fn.AddValue(bFast, lir.OpLoad, ptrT, 8, "", topPtr)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", frame, oldTop)
		bmPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackFrameBitmapOffset, "", frame)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", bmPtr, bitmap)
		// Combine nwords @16 (uint32) and chunkMark=0 @20 (uint32) into one 64-bit store.
		c3 := fn.AddValue(bFast, lir.OpConstInt, wordT, 3, "")
		nwords := fn.AddValue(bFast, lir.OpLShr, wordT, 0, "", payAligned, c3)
		nwPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackFrameNWordsOffset, "", frame)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", nwPtr, nwords)
		owPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackFrameOwnerOffset, "", frame)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", owPtr, ch)
		payPtr := fn.AddValue(bFast, lir.OpFieldPtr, ptrT, gc.DStackFrameHeaderSize, "", frame)
		z8b := fn.AddValue(bFast, lir.OpConstInt, i8T, 0, "")
		_ = fn.AddValue(bFast, lir.OpMemset, voidT, 8, "", payPtr, z8b, payAligned)
		nextSp := fn.AddValue(bFast, lir.OpIAdd, wordT, 0, "", sp, totalAligned)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", spPtr, nextSp)
		_ = fn.AddValue(bFast, lir.OpStore, voidT, 8, "", topPtr, frame)
		fn.SetBlock(bFast, lir.BlockPlain, nil, []ssa.BlockID{bRet})

		slow := fn.AddValue(bSlow, lir.OpCall, ptrT, 0, "runtime.dstackPushSlow", payBytes, bitmap)
		fn.Value(slow).AddFlags(lir.FlagTail | lir.FlagNoUnwind | lir.FlagCold)
		fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bRet})

		res := fn.AddValue(bRet, lir.OpPhi, ptrT, 0, "", frame, slow)
		fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{res}, nil)
		return true
	}
	return false
}

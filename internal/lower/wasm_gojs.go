package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const gojsRawImportPrefix = "__llgo_gojs_raw."

func (pl *pkgLowerer) applyWasmFuncSpec(spec *lir.FuncSpec, fn goir.Func) {
	if pl.opts.Target == nil || !pl.opts.Target.IsWasm() {
		return
	}
	if fn.IsDefined() && fn.WasmExportName() != "" {
		spec.Platform.WasmExportName = fn.WasmExportName()
	} else if fn.IsDecl() && fn.WasmImportMod() != "" && fn.WasmImportName() != "" {
		if pl.isGoJSSPImport(fn) {
			spec.Linkage = lir.LinkWeakODR
			spec.Attr |= lir.AttrNoUnwind | lir.AttrNoInline
		} else {
			spec.Platform.WasmImportMod = fn.WasmImportMod()
			spec.Platform.WasmImportName = fn.WasmImportName()
		}
	}
}

// isGoJSSPImport reports whether fn is a //go:wasmimport gojs declaration on
// 32-bit js/wasm that must be bridged to Go's standard wasm_exec.js SP-frame
// calling convention (single i32 stack-frame pointer argument, void result).
func (pl *pkgLowerer) isGoJSSPImport(fn goir.Func) bool {
	return pl.opts.Target != nil &&
		pl.opts.Target.IsWasm() &&
		strings.EqualFold(pl.opts.Target.GOOS, "js") &&
		pl.tl.addrSize == 4 &&
		fn.IsDecl() &&
		fn.WasmImportMod() == "gojs" &&
		fn.WasmImportName() != ""
}

func gojsAlignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func gojsABISizeAlign(t goir.Type) (size, align int64) {
	switch t.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeUint8:
		return 1, 1
	case goir.TypeInt16, goir.TypeUint16:
		return 2, 2
	case goir.TypeInt32, goir.TypeUint32, goir.TypeFloat32:
		return 4, 4
	case goir.TypeInt, goir.TypeInt64, goir.TypeUint, goir.TypeUint64,
		goir.TypeUintptr, goir.TypeFloat64, goir.TypePointer, goir.TypeUnsafePtr:
		return 8, 8
	case goir.TypeString:
		return 16, 8
	case goir.TypeSlice:
		return 24, 8
	default:
		al := t.Align()
		if al < 1 {
			al = 1
		}
		return t.Size(), al
	}
}

func (pl *pkgLowerer) ensureGoJSRawImport(importName string) string {
	rawSym := gojsRawImportPrefix + importName
	if !pl.seenFuncs[rawSym] {
		pl.cgu.AddFunc(lir.FuncSpec{
			Sym:     rawSym,
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
			Attr:    lir.AttrNoUnwind,
			Sig: lir.FuncSig{
				CallConv: lir.CCC,
				Params:   []lir.ParamSpec{{TypeID: pl.tl.i32T}},
			},
			Platform: lir.PlatformAttr{
				WasmImportMod:  "gojs",
				WasmImportName: importName,
			},
		})
		pl.seenFuncs[rawSym] = true
	}
	return rawSym
}

func (pl *pkgLowerer) ensureGoJSCurrentSPGlobal() {
	const sym = "runtime.jsCurrentSP"
	if pl.seenGlobals[sym] {
		return
	}
	for i := range pl.cgu.Globals {
		if pl.cgu.Globals[i].Sym == sym {
			pl.seenGlobals[sym] = true
			return
		}
	}
	pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
		Sym:        sym,
		TypeID:     pl.tl.i32T,
		Linkage:    lir.LinkExternal,
		Align:      4,
		ExternDecl: true,
	})
	pl.seenGlobals[sym] = true
}

// synthesizeGoJSImportBridge populates lirFn with a LinkWeakODR wrapper that
// marshals Go parameters into a Go GOARCH=wasm ABI0 frame (starting at sp+8),
// updates runtime.jsCurrentSP for re-entrant getsp(), calls the raw wasm_exec.js
// import gojs.<name>(sp), restores runtime.jsCurrentSP, and unmarshals results.
func (pl *pkgLowerer) synthesizeGoJSImportBridge(lirFn *lir.Func, goFn goir.Func, lsig loweredSig) {
	rawSym := pl.ensureGoJSRawImport(goFn.WasmImportName())
	pl.ensureGoJSCurrentSPGlobal()

	sig := goFn.Sig()
	nIn := sig.NumParams()
	nOut := sig.NumResults()

	paramOffs := make([]int64, nIn)
	off := int64(8) // reserve 8-byte Go return-PC slot at sp+0
	for i := range nIn {
		sz, al := gojsABISizeAlign(sig.Param(i))
		off = gojsAlignUp(off, al)
		paramOffs[i] = off
		off += sz
	}
	off = gojsAlignUp(off, 8)
	resOffs := make([]int64, nOut)
	for j := range nOut {
		sz, al := gojsABISizeAlign(sig.Result(j))
		off = gojsAlignUp(off, al)
		resOffs[j] = off
		off += sz
	}
	frameSize := gojsAlignUp(off, 8)

	b0 := lirFn.AddBlock()
	var sretSlot ssa.ValueID
	if lsig.hasSRet {
		sretSlot = lirFn.AddValue(b0, lir.OpParam, pl.tl.ptrT, 0, "sret")
	}
	inVals := make([]ssa.ValueID, nIn)
	for i := range nIn {
		physIdx := i + lsig.paramOffset
		inVals[i] = lirFn.AddValue(b0, lir.OpParam, lsig.sig.Params[physIdx].TypeID, int64(physIdx), "")
	}

	frame := lirFn.AddValue(b0, lir.OpStackAlloc, pl.tl.ptrT, frameSize, "gojs_sp")
	lirFn.Value(frame).AddFlags(lir.EncodeAlignFlag(8))
	zeroByte := lirFn.AddValue(b0, lir.OpConstInt, pl.tl.i8T, 0, "")
	szVal := lirFn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, frameSize, "")
	lirFn.AddValue(b0, lir.OpMemset, pl.tl.voidT, 8, "", frame, zeroByte, szVal)

	fieldPtrAt := func(base ssa.ValueID, byteOff int64) ssa.ValueID {
		if byteOff == 0 {
			return base
		}
		return lirFn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, byteOff, "", base)
	}
	storePtr64 := func(ptrVal ssa.ValueID, byteOff int64) {
		p32 := lirFn.AddValue(b0, lir.OpPtrToInt, pl.tl.i32T, 0, "", ptrVal)
		p64 := lirFn.AddValue(b0, lir.OpZExt, pl.tl.i64T, 0, "", p32)
		lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 8, "", fieldPtrAt(frame, byteOff), p64)
	}
	loadPtr64 := func(byteOff int64) ssa.ValueID {
		p64 := lirFn.AddValue(b0, lir.OpLoad, pl.tl.i64T, 8, "", fieldPtrAt(frame, byteOff))
		p32 := lirFn.AddValue(b0, lir.OpTrunc, pl.tl.i32T, 0, "", p64)
		return lirFn.AddValue(b0, lir.OpIntToPtr, pl.tl.ptrT, 0, "", p32)
	}

	for i := range nIn {
		pt := sig.Param(i)
		bo := paramOffs[i]
		v := inVals[i]
		switch pt.Kind() {
		case goir.TypeBool:
			b8 := lirFn.AddValue(b0, lir.OpZExt, pl.tl.i8T, 0, "", v)
			lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 1, "", fieldPtrAt(frame, bo), b8)
		case goir.TypePointer, goir.TypeUnsafePtr:
			storePtr64(v, bo)
		case goir.TypeString:
			p := lirFn.AddValue(b0, lir.OpSelectN, pl.tl.ptrT, 0, "", v)
			l := lirFn.AddValue(b0, lir.OpSelectN, pl.tl.wordT, int64(pl.tl.strLenFieldIdx), "", v)
			storePtr64(p, bo)
			lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 8, "", fieldPtrAt(frame, bo+8), l)
		case goir.TypeSlice:
			p := lirFn.AddValue(b0, lir.OpSelectN, pl.tl.ptrT, 0, "", v)
			l := lirFn.AddValue(b0, lir.OpSelectN, pl.tl.wordT, int64(pl.tl.sliceLenFieldIdx), "", v)
			c := lirFn.AddValue(b0, lir.OpSelectN, pl.tl.wordT, int64(pl.tl.sliceCapFieldIdx), "", v)
			storePtr64(p, bo)
			lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 8, "", fieldPtrAt(frame, bo+8), l)
			lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 8, "", fieldPtrAt(frame, bo+16), c)
		default:
			_, al := gojsABISizeAlign(pt)
			lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, al, "", fieldPtrAt(frame, bo), v)
		}
	}

	spGlob := lirFn.AddValue(b0, lir.OpSymAddr, pl.tl.ptrT, 0, "runtime.jsCurrentSP")
	prevSP := lirFn.AddValue(b0, lir.OpLoad, pl.tl.i32T, 4, "", spGlob)
	frameSP := lirFn.AddValue(b0, lir.OpPtrToInt, pl.tl.i32T, 0, "", frame)
	lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 4, "", spGlob, frameSP)
	callID := lirFn.AddValue(b0, lir.OpCall, pl.tl.voidT, int64(lir.CCC), rawSym, frameSP)
	lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, 4, "", spGlob, prevSP)

	if nOut == 0 {
		lirFn.SetBlock(b0, lir.BlockRet, nil, nil)
		return
	}

	resVals := make([]ssa.ValueID, nOut)
	for j := range nOut {
		rt := sig.Result(j)
		bo := resOffs[j]
		switch rt.Kind() {
		case goir.TypeBool:
			b8 := lirFn.AddValue(b0, lir.OpLoad, pl.tl.i8T, 1, "", fieldPtrAt(frame, bo))
			z8 := lirFn.AddValue(b0, lir.OpConstInt, pl.tl.i8T, 0, "")
			resVals[j] = lirFn.AddValue(b0, lir.OpICmp, pl.tl.i1T, lir.ICmpNE, "", b8, z8)
		case goir.TypePointer, goir.TypeUnsafePtr:
			resVals[j] = loadPtr64(bo)
		case goir.TypeString:
			p := loadPtr64(bo)
			l := lirFn.AddValue(b0, lir.OpLoad, pl.tl.wordT, 8, "", fieldPtrAt(frame, bo+8))
			z := lirFn.AddValue(b0, lir.OpConstZero, pl.tl.strHdrT, 0, "")
			s1 := lirFn.AddValue(b0, lir.OpInsertValue, pl.tl.strHdrT, 0, "", z, p)
			resVals[j] = lirFn.AddValue(b0, lir.OpInsertValue, pl.tl.strHdrT, int64(pl.tl.strLenFieldIdx), "", s1, l)
		case goir.TypeSlice:
			p := loadPtr64(bo)
			l := lirFn.AddValue(b0, lir.OpLoad, pl.tl.wordT, 8, "", fieldPtrAt(frame, bo+8))
			c := lirFn.AddValue(b0, lir.OpLoad, pl.tl.wordT, 8, "", fieldPtrAt(frame, bo+16))
			z := lirFn.AddValue(b0, lir.OpConstZero, pl.tl.sliceHdrT, 0, "")
			s1 := lirFn.AddValue(b0, lir.OpInsertValue, pl.tl.sliceHdrT, 0, "", z, p)
			s2 := lirFn.AddValue(b0, lir.OpInsertValue, pl.tl.sliceHdrT, int64(pl.tl.sliceLenFieldIdx), "", s1, l)
			resVals[j] = lirFn.AddValue(b0, lir.OpInsertValue, pl.tl.sliceHdrT, int64(pl.tl.sliceCapFieldIdx), "", s2, c)
		default:
			physT, _ := pl.tl.lowerSSAType(rt.ID())
			_, al := gojsABISizeAlign(rt)
			resVals[j] = lirFn.AddValue(b0, lir.OpLoad, physT, al, "", fieldPtrAt(frame, bo))
		}
	}

	if lsig.hasSRet {
		for j, rv := range resVals {
			rt := sig.Result(j)
			dst := fieldPtrAt(sretSlot, lsig.sretResultOffset[j])
			lirFn.AddValue(b0, lir.OpStore, pl.tl.voidT, max(rt.Align(), 1), "", dst, rv)
		}
		lirFn.SetBlock(b0, lir.BlockRet, nil, nil)
		return
	}
	lirFn.SetBlock(b0, lir.BlockRet, resVals, nil)
}

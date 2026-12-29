package lower

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (pl *pkgLowerer) internConstIfaceBox(srcT goir.Type, arg goir.Value) (string, bool) {
	sz := srcT.Size()
	if sz <= 0 || !arg.Valid() || arg.Type().Size() != sz {
		return "", false
	}
	align := max(srcT.Align(), 1)
	k := srcT.Kind()
	var key string
	var data []byte
	var relocs []lir.Reloc
	switch arg.Op() {
	case goir.OpConstInt:
		if k < goir.TypeBool || k > goir.TypeUintptr || (sz != 1 && sz != 2 && sz != 4 && sz != 8) {
			return "", false
		}
		bits := uint64(arg.AuxInt())
		switch sz {
		case 1:
			bits &= 0xff
		case 2:
			bits &= 0xffff
		case 4:
			bits &= 0xffffffff
		}
		if bits == 0 {
			key = "z:" + strconv.FormatInt(sz, 10) + ":" + strconv.FormatInt(align, 10)
		} else {
			key = "i:" + strconv.FormatInt(sz, 10) + ":" + strconv.FormatInt(align, 10) + ":" + strconv.FormatUint(bits, 16)
			data = make([]byte, sz)
			switch sz {
			case 1:
				data[0] = byte(bits)
			case 2:
				binary.LittleEndian.PutUint16(data, uint16(bits))
			case 4:
				binary.LittleEndian.PutUint32(data, uint32(bits))
			case 8:
				binary.LittleEndian.PutUint64(data, bits)
			}
		}
	case goir.OpConstFloat:
		if !((k == goir.TypeFloat32 && sz == 4) || (k == goir.TypeFloat64 && sz == 8)) {
			return "", false
		}
		bits := uint64(arg.AuxInt())
		if sz == 4 {
			bits = uint64(uint32(bits))
		}
		if bits == 0 {
			key = "z:" + strconv.FormatInt(sz, 10) + ":" + strconv.FormatInt(align, 10)
		} else {
			key = "f:" + strconv.FormatInt(sz, 10) + ":" + strconv.FormatInt(align, 10) + ":" + strconv.FormatUint(bits, 16)
			data = make([]byte, sz)
			if sz == 4 {
				binary.LittleEndian.PutUint32(data, uint32(bits))
			} else {
				binary.LittleEndian.PutUint64(data, bits)
			}
		}
	case goir.OpConstString:
		ws := pl.tl.wordSize
		if k != goir.TypeString || sz != 2*ws {
			return "", false
		}
		s := arg.SymName()
		if len(s) == 0 {
			key = "z:" + strconv.FormatInt(sz, 10) + ":" + strconv.FormatInt(align, 10)
		} else {
			key = "s:" + strconv.FormatInt(align, 10) + ":" + s
			strSym := pl.internStringLit(s)
			data = make([]byte, sz)
			if ws == 8 {
				binary.LittleEndian.PutUint64(data[8:16], uint64(len(s)))
			} else {
				binary.LittleEndian.PutUint32(data[4:8], uint32(len(s)))
			}
			relocs = []lir.Reloc{{Offset: 0, Sym: strSym, Kind: lir.RelocAbsPtr}}
		}
	case goir.OpConstZero, goir.OpConstNil:
		if sz > 64 {
			return "", false
		}
		key = "z:" + strconv.FormatInt(sz, 10) + ":" + strconv.FormatInt(align, 10)
	default:
		return "", false
	}
	if sym, ok := pl.constBoxSyms[key]; ok {
		return sym, true
	}
	if pl.constBoxSyms == nil {
		pl.constBoxSyms = make(map[string]string)
	}
	sym := pl.addGlobal(lir.Global{
		Sym:         pl.pkg.PkgPath() + ".$cbox." + strconv.Itoa(len(pl.constBoxSyms)),
		TypeID:      pl.cgu.AddArrayType(pl.tl.i8T, sz),
		Linkage:     lir.LinkPrivate,
		Vis:         lir.VisHidden,
		Const:       true,
		UnnamedAddr: true,
		Align:       int32(align),
		Data:        data,
		Relocs:      relocs,
	})
	pl.constBoxSyms[key] = sym
	return sym, true
}

func (fl *funcLowerer) lowerMakeIface(v goir.Value) error {
	srcT := fl.pl.pkg.Type(v.AuxType())
	if v.AuxType() == 0 && v.NumArgs() >= 1 {
		srcT = v.Arg(0).Type()
	}
	resTypes := fl.dataResultTypes(v)
	var dstT goir.Type
	if len(resTypes) > 0 {
		dstT = resTypes[0]
	}

	// Interface-to-interface conversion (non-empty -> any, or superset -> subset
	// non-empty interface such as http.ResponseWriter -> io.Writer).
	if v.NumArgs() >= 1 && srcT.Kind() == goir.TypeInterface {
		srcVal := fl.getVal(v.ArgID(0))
		srcTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", srcVal)
		srcData := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", srcVal)
		fl.registerBaseOf(srcData, srcVal)
		tabPtr := srcTab
		if dstT.Valid() && dstT.Kind() == goir.TypeInterface {
			switch {
			case dstT.IsEmptyInterface() && !srcT.IsEmptyInterface():
				tabPtr = fl.emitItabType(srcTab)
			case !dstT.IsEmptyInterface() && !srcT.Identical(dstT):
				isEfaceVal := int64(0)
				if srcT.IsEmptyInterface() {
					isEfaceVal = 1
				}
				isEface := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, isEfaceVal, "")
				rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), dstT))
				tabPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.assertI2ITab", rttiPtr, isEface, srcTab)
				fl.setValDebug(tabPtr, v)
				fl.markSafepoint(tabPtr, nil)
				fl.wrapDeferInvokeIfNeeded(tabPtr)
				// Trap cleanly via runtime.panicAssert if a non-nil interface fails
				// I2I conversion instead of returning a nil itab that later SIGSEGVs.
				nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
				srcNonNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", srcTab, nullPtr)
				tabIsNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", tabPtr, nullPtr)
				failed := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i1T, 0, "", srcNonNil, tabIsNil)
				fl.lirFn.Value(failed).AddFlags(lir.FlagUnlikely)
				bFail := fl.lirFn.AddBlock()
				bOK := fl.lirFn.AddBlock()
				fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{failed}, []ssa.BlockID{bFail, bOK})
				pCall := fl.lirFn.AddValue(bFail, lir.OpCall, fl.tl.voidT, 0, "runtime.panicAssert", rttiPtr, isEface, srcTab)
				fl.finishPanicBlock(bFail, pCall, v)
				fl.curBlk = bOK
			}
		}
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.ifaceHdrT, 0, "")
		i1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, 0, "", z, tabPtr)
		i2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, int64(fl.tl.ifaceDataFieldIdx), "", i1, srcData)
		if len(resTypes) > 0 {
			fl.registerGCRoot(i2, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, i2)
		return nil
	}

	rttiSym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), srcT)
	rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
	tabPtr := rttiPtr
	if dstT.Valid() && dstT.Kind() == goir.TypeInterface && !dstT.IsEmptyInterface() {
		itabSym := reflectdata.ITabSymbol(dstT, srcT)
		if fl.pl.seenGlobals[itabSym] {
			tabPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, itabSym)
		} else {
			// Dynamic itab fallback when static itab was omitted (e.g. //go:nointerface).
			isEface := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 1, "")
			dstRTTI := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), dstT))
			tabPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.assertI2ITab", dstRTTI, isEface, rttiPtr)
			fl.setValDebug(tabPtr, v)
			fl.markSafepoint(tabPtr, nil)
			fl.wrapDeferInvokeIfNeeded(tabPtr)
			nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
			tabIsNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", tabPtr, nullPtr)
			fl.lirFn.Value(tabIsNil).AddFlags(lir.FlagUnlikely)
			bFail := fl.lirFn.AddBlock()
			bOK := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{tabIsNil}, []ssa.BlockID{bFail, bOK})
			pCall := fl.lirFn.AddValue(bFail, lir.OpCall, fl.tl.voidT, 0, "runtime.panicAssert", dstRTTI, isEface, rttiPtr)
			fl.finishPanicBlock(bFail, pCall, v)
			fl.curBlk = bOK
		}
	}

	var dataPtr ssa.ValueID
	isStaticBox := false
	if v.NumArgs() == 0 {
		dataPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	} else {
		argGo := v.Arg(0)
		argVal := fl.getVal(v.ArgID(0))
		if srcT.Valid() && srcT.Size() == 0 {
			// Zero-sized concrete value (struct{}, [0]T, empty named struct):
			// reuse static non-nil runtime.gcZeroBase with zero heap allocation,
			// zero stack box slot, and zero runtime.convT call.
			dataPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
			isStaticBox = true
		} else if isSingleGoPtrKind(argGo.Type()) {
			dataPtr = argVal
		} else if goir.IsDirectIface(argGo.Type()) {
			if path, ok := fl.tl.tm.DirectIfaceLeafPath(argGo.Type()); ok {
				if leaf, ok := fl.extractPtrLeaf(argVal, path); ok {
					dataPtr = leaf
				}
			}
			if dataPtr == ssa.NoValue {
				dataPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
			}
		} else if cboxSym, ok := fl.pl.internConstIfaceBox(srcT, argGo); ok {
			// Compile-time constant concrete value: box into deduplicated
			// read-only rodata global with zero heap allocation and zero convT.
			dataPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, cboxSym)
			isStaticBox = true
		} else if v.HasFlag(goir.FlagCrossSuspend) && v.NumArgs() == 2 {
			boxSlot := fl.getVal(v.ArgID(1))
			if isLargeAggregate(argGo.Type()) {
				sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, argGo.Type().Size(), "")
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(argGo.Type().Align(), 1), "", boxSlot, argVal, sz)
			} else if argGo.Type().Size() > 0 {
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(argGo.Type().Align(), 1), "", boxSlot, argVal)
			}
			fl.noWBSet[boxSlot] = true
			dataPtr = boxSlot
		} else if boxSlot, hasSlot := fl.preBoxSlot[v.ID()]; hasSlot {
			if isLargeAggregate(argGo.Type()) {
				sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, argGo.Type().Size(), "")
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(argGo.Type().Align(), 1), "", boxSlot, argVal, sz)
			} else if argGo.Type().Size() > 0 {
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(argGo.Type().Align(), 1), "", boxSlot, argVal)
			}
			if v.HasFlag(goir.FlagDStack) {
				// Non-escaping interface boxing: reuse entry-block stack boxSlot directly.
				dataPtr = boxSlot
			} else {
				dataPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.convT", rttiPtr, boxSlot)
				fl.lirFn.Value(dataPtr).AddFlags(lir.FlagNoUnwind)
				var ka []ssa.ValueID
				if !isLargeAggregate(argGo.Type()) && argGo.Type().HasPointers() {
					ka = []ssa.ValueID{argVal}
				}
				fl.markSafepoint(dataPtr, ka)
			}
		} else {
			// Large aggregate boxing: argVal is already a pointer to the value.
			dataPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.convT", rttiPtr, argVal)
			fl.lirFn.Value(dataPtr).AddFlags(lir.FlagNoUnwind)
			fl.markSafepoint(dataPtr, nil)
		}
	}

	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.ifaceHdrT, 0, "")
	i1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, 0, "", z, tabPtr)
	i2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, int64(fl.tl.ifaceDataFieldIdx), "", i1, dataPtr)
	if len(resTypes) > 0 && !isStaticBox {
		fl.registerGCRoot(i2, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, i2)
	return nil
}

// emitItabType lowers non-empty interface itab -> *abi.Type inline as
// `tab == nil ? nil : *(tab + wordSize)`, avoiding an out-of-line call to
// runtime.itabType and caller-saved register spills on hot interface paths.
func (fl *funcLowerer) emitItabType(tab ssa.ValueID) ssa.ValueID {
	nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	nonNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", tab, nullPtr)
	bLoad := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{nonNil}, []ssa.BlockID{bLoad, bDone})

	typSlot := fl.lirFn.AddValue(bLoad, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "itab.typ", tab)
	typPtr := fl.lirFn.AddValue(bLoad, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", typSlot)
	fl.lirFn.SetBlock(bLoad, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	fl.curBlk = bDone
	// Predecessor order of bDone is strictly [origBlk (nil), bLoad (non-nil)].
	return fl.lirFn.AddValue(bDone, lir.OpPhi, fl.tl.ptrT, 0, "", nullPtr, typPtr)
}

func (fl *funcLowerer) lowerIfaceType(v goir.Value) error {
	ifc := fl.getVal(v.ArgID(0))
	tab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", ifc)
	if it := v.Arg(0).Type(); it.Kind() == goir.TypeInterface && !it.IsEmptyInterface() {
		fl.valMap[v.ID()] = fl.emitItabType(tab)
		return nil
	}
	fl.valMap[v.ID()] = tab
	return nil
}

func (fl *funcLowerer) lowerTypeAssert(v goir.Value) error {
	ifc := fl.getVal(v.ArgID(0))
	srcT := v.Arg(0).Type()
	targetT := fl.pl.pkg.Type(v.AuxType())
	resTypes := fl.dataResultTypes(v)
	commaOK := len(resTypes) >= 2

	tab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", ifc)
	data := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", ifc)
	fl.registerBaseOf(data, ifc)

	isEfaceVal := int64(0)
	if srcT.Kind() == goir.TypeInterface && srcT.IsEmptyInterface() {
		isEfaceVal = 1
	}
	isEface := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, isEfaceVal, "")
	rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), targetT))

	// Interface-to-interface assertions delegate to runtime.assertI2I2 / assertI2I.
	if targetT.Kind() == goir.TypeInterface {
		var ok ssa.ValueID
		var outIface ssa.ValueID
		if targetT.IsEmptyInterface() {
			nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
			ok = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", tab, nullPtr)
			outTab := tab
			if isEfaceVal == 0 {
				outTab = fl.emitItabType(tab)
			}
			z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.ifaceHdrT, 0, "")
			i1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, 0, "", z, outTab)
			outIface = fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, int64(fl.tl.ifaceDataFieldIdx), "", i1, data)
		} else {
			outTab := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.assertI2ITab", rttiPtr, isEface, tab)
			fl.markSafepoint(outTab, nil)
			if fl.hasDefer {
				bNorm := fl.lirFn.AddBlock()
				bLPad := fl.getSharedDeferLPad()
				fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{outTab}, []ssa.BlockID{bNorm, bLPad})
				fl.curBlk = bNorm
			}
			nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
			ok = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", outTab, nullPtr)
			z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.ifaceHdrT, 0, "")
			i1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, 0, "", z, outTab)
			outIface = fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.ifaceHdrT, int64(fl.tl.ifaceDataFieldIdx), "", i1, data)
		}
		if commaOK {
			if targetT.HasPointers() {
				fl.registerGCRoot(outIface, targetT.ID())
			}
			fl.tupleResults[v.ID()] = []ssa.ValueID{outIface, ok}
			return nil
		}
		bHit := fl.lirFn.AddBlock()
		bFail := fl.lirFn.AddBlock()
		fl.lirFn.Value(ok).AddFlags(lir.FlagLikely)
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{ok}, []ssa.BlockID{bHit, bFail})
		pCall := fl.lirFn.AddValue(bFail, lir.OpCall, fl.tl.voidT, 0, "runtime.panicAssert", rttiPtr, isEface, tab)
		fl.finishPanicBlock(bFail, pCall, v)
		fl.curBlk = bHit
		if targetT.HasPointers() {
			fl.registerGCRoot(outIface, targetT.ID())
		}
		fl.bindSingleOrTuple(v, outIface)
		return nil
	}

	// Concrete target type T: inline RTTI pointer equality fast path plus
	// inline abi.Type.hash mismatch fast-reject (offset 2*wordSize), falling
	// back to runtime.assertI2TCheck only on the rare cross-module hash match.
	var ok ssa.ValueID
	nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	hashOff := 2 * fl.tl.wordSize
	if isEfaceVal != 0 {
		// Fast path: exact RTTI pointer match falls straight through to bFastDone
		// with ok=true (zero taken branches and zero cset/ccmp on hit).
		fastHit := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", tab, rttiPtr)
		cTrue := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
		expectHit := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", fastHit, cTrue)
		bFastDone := fl.lirFn.AddBlock()
		bNotEq := fl.lirFn.AddBlock()
		bHash := fl.lirFn.AddBlock()
		bSlow := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{expectHit}, []ssa.BlockID{bFastDone, bNotEq})

		isNil := fl.lirFn.AddValue(bNotEq, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", tab, nullPtr)
		cNilFalse := fl.lirFn.AddValue(bNotEq, lir.OpConstInt, fl.tl.i1T, 0, "")
		fl.lirFn.SetBlock(bNotEq, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bFastDone, bHash})

		actHashPtr := fl.lirFn.AddValue(bHash, lir.OpFieldPtr, fl.tl.ptrT, hashOff, "type.hash", tab)
		wantHashPtr := fl.lirFn.AddValue(bHash, lir.OpFieldPtr, fl.tl.ptrT, hashOff, "type.hash", rttiPtr)
		actHash := fl.lirFn.AddValue(bHash, lir.OpLoad, fl.tl.i32T, 4, "", actHashPtr)
		wantHash := fl.lirFn.AddValue(bHash, lir.OpLoad, fl.tl.i32T, 4, "", wantHashPtr)
		sameHash := fl.lirFn.AddValue(bHash, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", actHash, wantHash)
		cHashFalse := fl.lirFn.AddValue(bHash, lir.OpConstInt, fl.tl.i1T, 0, "")
		fl.lirFn.SetBlock(bHash, lir.BlockIf, []ssa.ValueID{sameHash}, []ssa.BlockID{bSlow, bFastDone})

		slowOK := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.i1T, 0, "runtime.assertI2TCheck", rttiPtr, isEface, tab)
		fl.lirFn.Value(slowOK).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bFastDone})

		fl.curBlk = bFastDone
		// Predecessor order of bFastDone: [origBlk, bNotEq, bHash, bSlow].
		ok = fl.lirFn.AddValue(bFastDone, lir.OpPhi, fl.tl.i1T, 0, "", cTrue, cNilFalse, cHashFalse, slowOK)
	} else {
		nonNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", tab, nullPtr)
		cFalse := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 0, "")
		bCheck := fl.lirFn.AddBlock()
		bMergeOK := fl.lirFn.AddBlock()
		bTypNotEq := fl.lirFn.AddBlock()
		bHash := fl.lirFn.AddBlock()
		bSlow := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{nonNil}, []ssa.BlockID{bCheck, bMergeOK})

		typSlot := fl.lirFn.AddValue(bCheck, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "itab.typ", tab)
		actualTyp := fl.lirFn.AddValue(bCheck, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", typSlot)
		fastHit := fl.lirFn.AddValue(bCheck, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", actualTyp, rttiPtr)
		cTrue := fl.lirFn.AddValue(bCheck, lir.OpConstInt, fl.tl.i1T, 1, "")
		expectHit := fl.lirFn.AddValue(bCheck, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", fastHit, cTrue)
		fl.lirFn.SetBlock(bCheck, lir.BlockIf, []ssa.ValueID{expectHit}, []ssa.BlockID{bMergeOK, bTypNotEq})

		typNil := fl.lirFn.AddValue(bTypNotEq, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", actualTyp, nullPtr)
		cTypNilFalse := fl.lirFn.AddValue(bTypNotEq, lir.OpConstInt, fl.tl.i1T, 0, "")
		fl.lirFn.SetBlock(bTypNotEq, lir.BlockIf, []ssa.ValueID{typNil}, []ssa.BlockID{bMergeOK, bHash})

		actHashPtr := fl.lirFn.AddValue(bHash, lir.OpFieldPtr, fl.tl.ptrT, hashOff, "type.hash", actualTyp)
		wantHashPtr := fl.lirFn.AddValue(bHash, lir.OpFieldPtr, fl.tl.ptrT, hashOff, "type.hash", rttiPtr)
		actHash := fl.lirFn.AddValue(bHash, lir.OpLoad, fl.tl.i32T, 4, "", actHashPtr)
		wantHash := fl.lirFn.AddValue(bHash, lir.OpLoad, fl.tl.i32T, 4, "", wantHashPtr)
		sameHash := fl.lirFn.AddValue(bHash, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", actHash, wantHash)
		cHashFalse := fl.lirFn.AddValue(bHash, lir.OpConstInt, fl.tl.i1T, 0, "")
		fl.lirFn.SetBlock(bHash, lir.BlockIf, []ssa.ValueID{sameHash}, []ssa.BlockID{bSlow, bMergeOK})

		slowOK := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.i1T, 0, "runtime.assertI2TCheck", rttiPtr, isEface, tab)
		fl.lirFn.Value(slowOK).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bMergeOK})

		fl.curBlk = bMergeOK
		// Predecessor order of bMergeOK: [origBlk, bCheck, bTypNotEq, bHash, bSlow].
		ok = fl.lirFn.AddValue(bMergeOK, lir.OpPhi, fl.tl.i1T, 0, "", cFalse, cTrue, cTypNilFalse, cHashFalse, slowOK)
	}

	dstPhys, err := fl.tl.lowerSSAType(targetT.ID())
	if err != nil {
		return err
	}

	extractHit := func(blk ssa.BlockID) ssa.ValueID {
		if targetT.Size() == 0 {
			return fl.lirFn.AddValue(blk, lir.OpConstZero, dstPhys, 0, "")
		}
		if isSingleGoPtrKind(targetT) {
			return data
		}
		if goir.IsDirectIface(targetT) {
			return fl.wrapDirectIfaceLeaf(blk, targetT, dstPhys, data)
		}
		if isLargeAggregate(targetT) {
			slot, ok := fl.preAllocSlot[v.ID()]
			if !ok {
				slot = fl.emitHeapTempAlloc(blk, targetT, v)
			}
			sz := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.wordT, targetT.Size(), "")
			_ = fl.lirFn.AddValue(blk, lir.OpMemmove, fl.tl.voidT, max(targetT.Align(), 1), "", slot, data, sz)
			return slot
		}
		return fl.lirFn.AddValue(blk, lir.OpLoad, dstPhys, max(targetT.Align(), 1), "", data)
	}

	if commaOK {
		if targetT.Size() == 0 {
			zeroVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, dstPhys, 0, "")
			fl.tupleResults[v.ID()] = []ssa.ValueID{zeroVal, ok}
			return nil
		}
		bHit := fl.lirFn.AddBlock()
		bMiss := fl.lirFn.AddBlock()
		bMerge := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{ok}, []ssa.BlockID{bHit, bMiss})

		hitVal := extractHit(bHit)
		fl.lirFn.SetBlock(bHit, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

		var missVal ssa.ValueID
		if isLargeAggregate(targetT) {
			slot, ok := fl.preAllocSlot[v.ID()]
			if !ok {
				slot = fl.emitHeapTempAlloc(bMiss, targetT, v)
			} else {
				zByte := fl.lirFn.AddValue(bMiss, lir.OpConstInt, fl.tl.i8T, 0, "")
				sz := fl.lirFn.AddValue(bMiss, lir.OpConstInt, fl.tl.wordT, targetT.Size(), "")
				_ = fl.lirFn.AddValue(bMiss, lir.OpMemset, fl.tl.voidT, max(targetT.Align(), 1), "", slot, zByte, sz)
			}
			missVal = slot
		} else {
			missVal = fl.lirFn.AddValue(bMiss, lir.OpConstZero, dstPhys, 0, "")
		}
		fl.lirFn.SetBlock(bMiss, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

		fl.curBlk = bMerge
		var merged ssa.ValueID
		if isLargeAggregate(targetT) {
			if slot, ok := fl.preAllocSlot[v.ID()]; ok {
				merged = slot
			} else {
				merged = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", hitVal, missVal)
				fl.meta.rootInput.GCRoots[merged] = true
			}
		} else {
			merged = fl.lirFn.AddValue(bMerge, lir.OpPhi, dstPhys, 0, "", hitVal, missVal)
			if targetT.HasPointers() {
				fl.registerGCRoot(merged, targetT.ID())
			}
		}
		fl.tupleResults[v.ID()] = []ssa.ValueID{merged, ok}
		return nil
	}

	bHit := fl.lirFn.AddBlock()
	bFail := fl.lirFn.AddBlock()
	fl.lirFn.Value(ok).AddFlags(lir.FlagLikely)
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{ok}, []ssa.BlockID{bHit, bFail})
	pCall := fl.lirFn.AddValue(bFail, lir.OpCall, fl.tl.voidT, 0, "runtime.panicAssert", rttiPtr, isEface, tab)
	fl.finishPanicBlock(bFail, pCall, v)

	fl.curBlk = bHit
	val := extractHit(bHit)
	if targetT.HasPointers() && !isLargeAggregate(targetT) {
		fl.registerGCRoot(val, targetT.ID())
	}
	fl.bindSingleOrTuple(v, val)
	return nil
}

func (fl *funcLowerer) lowerIfaceCall(v goir.Value) error {
	ifc := fl.getVal(v.ArgID(0))
	itab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", ifc)
	recv := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", ifc)
	fl.registerBaseOf(recv, ifc)
	if !v.HasFlag(goir.FlagNonNil) && !fl.elidedNilCheck[v.ID()] {
		fl.emitNilCheckPtr(itab, v)
	}
	methodIdx := int64(0)
	nMethods := int64(1)
	if ifcT := v.Arg(0).Type(); ifcT.Kind() == goir.TypeInterface {
		if nm := ifcT.NumMethods(); nm > 0 {
			nMethods = int64(nm)
		}
		if ifcT.NumMethods() > 1 {
			want := v.SymName()
			if paren := strings.IndexByte(want, '('); paren >= 0 {
				want = want[:paren]
			}
			if dot := strings.LastIndexByte(want, '.'); dot >= 0 {
				want = want[dot+1:]
			}
			for mi := range ifcT.NumMethods() {
				if ifcT.Method(mi).Name == want {
					methodIdx = int64(mi)
					break
				}
			}
		}
	}
	funSlot := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.itabFunOffset()+methodIdx*fl.tl.wordSize, "itab.fun", itab)
	fnPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", funSlot)

	resTypes := fl.dataResultTypes(v)
	argTypes := make([]goir.Type, 0, v.NumArgs())
	// Receiver data pointer + remaining explicit call arguments.
	argTypes = append(argTypes, v.Arg(0).Type())
	for i := 1; i < v.NumArgs(); i++ {
		argTypes = append(argTypes, v.Arg(i).Type())
	}
	ls, err := fl.tl.lowerCallSig(argTypes, resTypes, directive.CallConvGo, false)
	if err != nil {
		return err
	}
	rawArgs := make([]ssa.ValueID, 0, v.NumArgs()+ls.paramOffset)
	var sretSlot ssa.ValueID
	if ls.hasSRet {
		sretSlot = fl.resolveSRetSlot(v, ls)
		rawArgs = append(rawArgs, sretSlot)
	}
	rawArgs = append(rawArgs, recv)
	for i := 1; i < v.NumArgs(); i++ {
		rawArgs = append(rawArgs, fl.getVal(v.ArgID(i)))
	}
	if fl.pl.facts != nil && fl.pl.facts.UsesDynamicIfaceMethod() {
		fl.emitDynamicIfaceClosureCtx(itab, nMethods, methodIdx)
	}
	return fl.emitGoCall(v, v.SymName(), lir.OpCallIndirect, fnPtr, rawArgs, ls, sretSlot, nil, true)
}

// emitDynamicIfaceClosureCtx propagates the closure context from a dynamic itab
// into tls.closureCtx right before OpIfaceCall invocation. Emitted only when
// whole-program IPA reports UsesDynamicIfaceMethod == true.
func (fl *funcLowerer) emitDynamicIfaceClosureCtx(itab ssa.ValueID, nMethods, methodIdx int64) {
	funOff := fl.tl.itabFunOffset()
	flagsOff := 2*fl.tl.wordSize + 4
	bDyn := fl.lirFn.AddBlock()
	bCall := fl.lirFn.AddBlock()
	cZero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, 0, "")
	if funOff >= flagsOff+4 {
		flagsPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, flagsOff, "itab.flags", itab)
		flags := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i32T, 4, "", flagsPtr)
		cOne := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, 1, "")
		masked := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i32T, 0, "", flags, cOne)
		hasCtx := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", masked, cZero)
		fl.lirFn.Value(hasCtx).AddFlags(lir.FlagUnlikely)
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{hasCtx}, []ssa.BlockID{bDyn, bCall})
		ctxSlot := fl.lirFn.AddValue(bDyn, lir.OpFieldPtr, fl.tl.ptrT, funOff+(nMethods+methodIdx)*fl.tl.wordSize, "itab.ctx", itab)
		ctxPtr := fl.lirFn.AddValue(bDyn, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", ctxSlot)
		setCtx := fl.lirFn.AddValue(bDyn, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", ctxPtr)
		fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetBlock(bDyn, lir.BlockPlain, nil, []ssa.BlockID{bCall})
		fl.curBlk = bCall
		return
	}
	cntAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.rtDynItabCount")
	cnt := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i32T, 4, "", cntAddr)
	hasDyn := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", cnt, cZero)
	fl.lirFn.Value(hasDyn).AddFlags(lir.FlagUnlikely)
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{hasDyn}, []ssa.BlockID{bDyn, bCall})
	idxVal := fl.lirFn.AddValue(bDyn, lir.OpConstInt, fl.tl.wordT, methodIdx, "")
	ctxPtr := fl.lirFn.AddValue(bDyn, lir.OpCall, fl.tl.ptrT, 0, "runtime.rtLookupDynItabCtx", itab, idxVal)
	fl.lirFn.Value(ctxPtr).AddFlags(lir.FlagNoUnwind)
	setCtx := fl.lirFn.AddValue(bDyn, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", ctxPtr)
	fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
	fl.lirFn.SetBlock(bDyn, lir.BlockPlain, nil, []ssa.BlockID{bCall})
	fl.curBlk = bCall
}

func (fl *funcLowerer) lowerDirectIfaceData(v goir.Value, p ssa.ValueID) error {
	if vt := v.Type(); goir.IsDirectIface(vt) && !isSingleGoPtrKind(vt) {
		dstPhys, err := fl.tl.lowerSSAType(vt.ID())
		if err != nil {
			return err
		}
		wrapped := fl.wrapDirectIfaceLeaf(fl.curBlk, vt, dstPhys, p)
		fl.registerGCRoot(wrapped, vt.ID())
		fl.valMap[v.ID()] = wrapped
		return nil
	}
	fl.valMap[v.ID()] = p
	return nil
}

func (fl *funcLowerer) wrapDirectIfaceLeaf(blk ssa.BlockID, targetT goir.Type, dstPhys lir.TypeID, leafPtr ssa.ValueID) ssa.ValueID {
	path, ok := fl.tl.tm.DirectIfaceLeafPath(targetT)
	if !ok || len(path) == 0 {
		return leafPtr
	}
	containerTypes := make([]lir.TypeID, len(path))
	curTID := dstPhys
	for i, idx := range path {
		containerTypes[i] = curTID
		ct := fl.pl.cgu.Type(curTID)
		switch ct.Kind() {
		case lir.PhysStruct:
			curTID = ct.FieldID(idx)
		case lir.PhysArray:
			curTID = ct.Elem().ID()
		default:
			return leafPtr
		}
	}
	cur := leafPtr
	for i := len(path) - 1; i >= 0; i-- {
		z := fl.lirFn.AddValue(blk, lir.OpConstZero, containerTypes[i], 0, "")
		cur = fl.lirFn.AddValue(blk, lir.OpInsertValue, containerTypes[i], int64(path[i]), "", z, cur)
	}
	return cur
}

func buildReflectDataOptions(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options, tm *typelayout.Mapper, mayRecover map[string]bool) reflectdata.Options {
	pkgPath := pkg.PkgPath()
	var liveMethodNames map[string]bool
	var dropStructFields func(string) bool
	var typelinkVisible func(string) bool
	pruneMT := false
	keepMethodMeta := false
	skipTypelinks := false
	openWorldTypelinks := false
	if facts != nil {
		keepMethodMeta = facts.MethodMetadataObservableForPkg(pkgPath)
		if liveNames := facts.LiveMethodNamesForPkg(pkgPath); liveNames != nil {
			pruneMT = true
			liveMethodNames = make(map[string]bool, len(liveNames))
			for _, mk := range liveNames {
				liveMethodNames[mk] = true
			}
		}
		caps := facts.ProgramCaps()
		sharedStd := facts.IsSharedStdPkg(pkgPath)
		closedDomain := facts.ClosedTypeDomain()
		skipTypelinks = !sharedStd && closedDomain && !facts.NeedsTypeLinksForPkg(pkgPath)
		openWorldTypelinks = sharedStd || caps.PluginHostOpenWorld || caps.UsesDirectTypeLinks || !closedDomain
		if !sharedStd && closedDomain && !caps.UsesDirectTypeLinks {
			dropStructFields = func(typeKey string) bool {
				return facts.CanDropStructFieldsForPkg(pkgPath, typeKey)
			}
			typelinkVisible = func(typeKey string) bool {
				return facts.IsReflectVisibleTypeForPkg(pkgPath, typeKey)
			}
		}
	}
	emitEHWrap := pkgPath != "runtime" && (opts.Target == nil || (!opts.Target.IsWasm() && !opts.Target.IsBareMetal()))
	return reflectdata.Options{
		PruneMethodTables:            pruneMT,
		KeepMethodMetadata:           keepMethodMeta,
		LiveMethodNames:              liveMethodNames,
		DropStructFields:             dropStructFields,
		SkipTypelinks:                skipTypelinks,
		TypelinkVisible:              typelinkVisible,
		OpenWorldTypelinks:           openWorldTypelinks,
		Target:                       opts.Target,
		GoVersion:                    opts.GoVersion,
		CallConv:                     opts.CallConv,
		HideInternalSymbols:          opts.HideInternalSymbols,
		KeepAuthoritativeMethodTypes: facts != nil,
		EmitEHWrap:                   emitEHWrap,
		MayRecover: func(sym string) bool {
			// Only consult IPA facts for package-defined targets whose FuncFacts
			// are guaranteed hashed into pkg's ComputeSliceHash object key. For
			// external boxed/promoted targets, fall back conservatively so object
			// cache keys never collide across differing external MayRecover facts.
			if pkg != nil && pkg.Func(sym).IsDefined() {
				return symMayRecoverForPkg(pkg, facts, mayRecover, sym)
			}
			return !isKnownNoRecoverCall(sym)
		},
		Types: tm,
	}
}

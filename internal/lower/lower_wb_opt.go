package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type freshRangeWB struct {
	baseGoID ssa.ValueID
	isSlice  bool
	off      int64
	size     int64
}

type byteSpan struct {
	lo int64
	hi int64
}

func spansOverlap(spans []byteSpan, lo, hi int64) bool {
	for _, s := range spans {
		if lo < s.hi && s.lo < hi {
			return true
		}
	}
	return false
}

// isStaticNonHeapGoIRValue reports whether v is provably free of Go GC heap
// pointers (every pointer word is either nil or references immutable static
// rodata, text, or package globals). When untouchedInitGlobals is non-nil
// (during package-var initialization before any call in pkg.init b0), loads
// from untouched package globals are also known to hold only static/zero words.
func (fl *funcLowerer) isStaticNonHeapGoIRValue(v goir.Value, untouchedInitGlobals map[string]bool) bool {
	return fl.isStaticNonHeapWithAllocs(v, untouchedInitGlobals, nil, 0)
}

func (fl *funcLowerer) isStaticNonHeapWithAllocs(v goir.Value, untouchedInitGlobals map[string]bool, staticAllocs map[ssa.ValueID]bool, depth int) bool {
	if !v.Valid() || depth > 8 {
		return false
	}
	switch v.Op() {
	case goir.OpConstNil, goir.OpConstZero, goir.OpConstInt, goir.OpConstFloat,
		goir.OpConstString, goir.OpUndef, goir.OpGlobalAddr, goir.OpFuncAddr:
		return true
	case goir.OpSelectN:
		if v.AuxInt() == 0 && v.NumArgs() > 0 {
			src := v.Arg(0)
			if src.Op() == goir.OpMakeClosure && goir.IsZeroAllocClosure(src) {
				return true
			}
			if src.Op() == goir.OpSliceMake || src.Op() == goir.OpMakeIface || src.Op() == goir.OpLoad {
				return fl.isStaticNonHeapWithAllocs(src, untouchedInitGlobals, staticAllocs, depth+1)
			}
		}
		return false
	case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpSlicePtr, goir.OpStringPtr:
		if v.NumArgs() > 0 {
			return fl.isStaticNonHeapWithAllocs(v.Arg(0), untouchedInitGlobals, staticAllocs, depth+1)
		}
		return false
	case goir.OpConvert:
		if v.NumArgs() == 0 {
			return false
		}
		sk, dk := v.Arg(0).Type().Kind(), v.Type().Kind()
		if (sk == goir.TypePointer || sk == goir.TypeUnsafePtr) &&
			(dk == goir.TypePointer || dk == goir.TypeUnsafePtr) {
			return fl.isStaticNonHeapWithAllocs(v.Arg(0), untouchedInitGlobals, staticAllocs, depth+1)
		}
		if sk == dk && (sk == goir.TypeString || sk == goir.TypeSlice || sk == goir.TypeInterface) {
			return fl.isStaticNonHeapWithAllocs(v.Arg(0), untouchedInitGlobals, staticAllocs, depth+1)
		}
		return false
	case goir.OpMakeClosure:
		return goir.IsZeroAllocClosure(v) || (v.HasFlag(goir.FlagCrossSuspend) && v.NumArgs() >= 2)
	case goir.OpSliceMake:
		if v.NumArgs() == 3 {
			return fl.isStaticNonHeapWithAllocs(v.Arg(0), untouchedInitGlobals, staticAllocs, depth+1)
		}
		if v.NumArgs() >= 1 && v.Arg(0).Op() == goir.OpConstInt && v.Arg(0).AuxInt() == 0 &&
			(v.NumArgs() < 2 || (v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == 0)) {
			return true
		}
		return false
	case goir.OpMakeIface:
		if v.NumArgs() == 0 {
			return true
		}
		dt := fl.pl.pkg.Type(v.AuxType())
		if v.AuxType() == 0 {
			dt = v.Arg(0).Type()
		}
		if !dt.Valid() {
			return false
		}
		if dt.Kind() == goir.TypeInterface {
			return fl.isStaticNonHeapWithAllocs(v.Arg(0), untouchedInitGlobals, staticAllocs, depth+1)
		}
		if dt.Size() == 0 {
			return true
		}
		if goir.IsDirectIface(dt) {
			return fl.isStaticNonHeapWithAllocs(v.Arg(0), untouchedInitGlobals, staticAllocs, depth+1)
		}
		if v.HasFlag(goir.FlagDStack) || goir.IsStaticBoxedConcreteMakeIface(v) || (v.HasFlag(goir.FlagCrossSuspend) && v.NumArgs() == 2) {
			return true
		}
		return false
	case goir.OpLoad:
		if v.NumArgs() == 0 {
			return false
		}
		if staticAllocs != nil {
			if rootAlloc, ok := rootLocalAllocDataID(v.Arg(0)); ok && staticAllocs[rootAlloc] {
				return true
			}
		}
		if gSym, ok := fl.rootGlobalSym(v.Arg(0)); ok {
			if untouchedInitGlobals != nil && untouchedInitGlobals[gSym] {
				return true
			}
			if fl.isConstPackageGlobal(gSym) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func rootLocalAllocDataID(v goir.Value) (ssa.ValueID, bool) {
	for depth := 0; depth < 8 && v.Valid(); depth++ {
		switch v.Op() {
		case goir.OpSelectN:
			if v.AuxInt() == 0 && v.NumArgs() > 0 && v.Arg(0).Op() == goir.OpAlloc {
				return v.ID(), true
			}
			return ssa.NoValue, false
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpConvert:
			if v.NumArgs() == 0 {
				return ssa.NoValue, false
			}
			v = v.Arg(0)
		default:
			return ssa.NoValue, false
		}
	}
	return ssa.NoValue, false
}

func (fl *funcLowerer) rootGlobalSym(v goir.Value) (string, bool) {
	for depth := 0; depth < 8 && v.Valid(); depth++ {
		switch v.Op() {
		case goir.OpGlobalAddr:
			return v.SymName(), true
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpConvert:
			if v.NumArgs() == 0 {
				return "", false
			}
			v = v.Arg(0)
		default:
			return "", false
		}
	}
	return "", false
}

func (fl *funcLowerer) isConstPackageGlobal(sym string) bool {
	if fl.constGlobals == nil {
		fl.constGlobals = make(map[string]bool)
		for gi := range fl.pl.pkg.NumGlobals() {
			g := fl.pl.pkg.Global(gi)
			if g.Const && !g.External && g.Sym != "" {
				fl.constGlobals[g.Sym] = true
			}
		}
	}
	return fl.constGlobals[sym]
}

// isPureNoSafepointBeforeWB reports whether w is guaranteed not to trigger GC,
// allocate on the heap, panic, or mutate arbitrary memory during a fresh-alloc
// initialization window.
func (fl *funcLowerer) isPureNoSafepointBeforeWB(w goir.Value) bool {
	switch w.Op() {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr,
		goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
		goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr,
		goir.OpStringLen, goir.OpStringPtr,
		goir.OpIfaceData, goir.OpIfaceType,
		goir.OpMakeTuple, goir.OpSelectN,
		goir.OpAdd, goir.OpSub, goir.OpMul,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot, goir.OpShl, goir.OpShr,
		goir.OpNeg, goir.OpNot,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
		goir.OpSliceSub:
		return true
	case goir.OpAlloc:
		allocT := fl.allocElemType(w)
		return allocT.Valid() && allocT.Size() <= maxStackSlotBytes
	case goir.OpMemZero:
		return true
	case goir.OpLoad:
		resTypes := fl.dataResultTypes(w)
		return len(resTypes) == 1 && (!isLargeAggregate(resTypes[0]) || resTypes[0].Size() <= maxStackSlotBytes)
	case goir.OpNilCheck:
		return w.HasFlag(goir.FlagNonNil) || fl.elidedNilCheck[w.ID()]
	case goir.OpMakeClosure:
		return goir.IsZeroAllocClosure(w) || (w.HasFlag(goir.FlagCrossSuspend) && w.NumArgs() >= 2)
	case goir.OpSliceMake:
		return w.NumArgs() == 3 ||
			(w.NumArgs() >= 1 && w.Arg(0).Op() == goir.OpConstInt && w.Arg(0).AuxInt() == 0 &&
				(w.NumArgs() < 2 || (w.Arg(1).Op() == goir.OpConstInt && w.Arg(1).AuxInt() == 0)))
	case goir.OpMakeIface:
		if w.NumArgs() == 0 {
			return true
		}
		dt := fl.pl.pkg.Type(w.AuxType())
		if w.AuxType() == 0 {
			dt = w.Arg(0).Type()
		}
		if !dt.Valid() {
			return false
		}
		var dstT goir.Type
		if resTypes := fl.dataResultTypes(w); len(resTypes) > 0 {
			dstT = resTypes[0]
		}
		if dt.Kind() == goir.TypeInterface {
			return !dstT.Valid() || dstT.Kind() != goir.TypeInterface || dstT.IsEmptyInterface() || dt.Identical(dstT)
		}
		if dstT.Valid() && dstT.Kind() == goir.TypeInterface && !dstT.IsEmptyInterface() {
			if !fl.pl.seenGlobals[reflectdata.ITabSymbol(dstT, dt)] {
				return false
			}
		}
		return dt.Size() == 0 || goir.IsDirectIface(dt) || w.HasFlag(goir.FlagDStack) || goir.IsStaticBoxedConcreteMakeIface(w) || (w.HasFlag(goir.FlagCrossSuspend) && w.NumArgs() == 2)
	case goir.OpConvert:
		if w.NumArgs() == 0 {
			return false
		}
		sk, dk := w.Arg(0).Type().Kind(), w.Type().Kind()
		if sk == goir.TypeSlice && (dk == goir.TypeString || dk == goir.TypeArray || dk == goir.TypePointer) {
			return false
		}
		if sk == goir.TypeString && dk == goir.TypeSlice {
			return false
		}
		if isIntTypeKind(sk) && dk == goir.TypeString {
			return false
		}
		if w.Type().IsNativeFunc() && sk == goir.TypeFunc {
			return false
		}
		return true
	default:
		return false
	}
}

// planBlockFreshAllocWBs performs a sound single-block lookahead to:
//  1. Elide write barriers for stores of static/nil values into freshly
//     allocated zeroed heap objects (OpHeapAlloc / OpSliceMake).
//  2. Replace pre+post range barriers on a single fresh multi-pointer store
//     with one post-store Dijkstra range barrier.
//  3. Coalesce K >= 2 heap-pointer field/element stores into the same fresh
//     zeroed object into plain stores + ONE trailing runtime.gcWriteBarrierRange.
//  4. In pkg.init b0 (before the first call/safepoint), elide write barriers
//     when storing static/nil values into still-unwritten package globals.
func (fl *funcLowerer) planBlockFreshAllocWBs(bid ssa.BlockID, gb goir.Block) {
	if !fl.pl.opts.GCCaps.NeedsWriteBarrier || fl.suppressWriteBarrier() {
		return
	}
	nVals := gb.NumValues()
	if nVals == 0 {
		return
	}

	// Pass 0+1: Track single-block local OpAlloc slots that never escape by
	// address and only ever receive static non-heap stores (e.g. composite
	// literal temporaries such as hpack.HeaderField{Name: "...", Value: "..."}),
	// fresh OpMapMake literals receiving only static non-heap values via
	// OpMapAssign(m, key, val), and (in pkg.init b0 before any arbitrary call)
	// still-unwritten package globals whose initial values are static/zero.
	staticAllocs := make(map[ssa.ValueID]bool)
	allocDerived := make(map[ssa.ValueID]ssa.ValueID)
	freshStaticMaps := make(map[ssa.ValueID]bool)
	var untouched map[string]bool
	pkgPath := fl.pl.pkg.PkgPath()
	if pkgPath != "runtime" && !strings.HasPrefix(pkgPath, "internal/runtime/") &&
		fl.goFn.Sym() == pkgPath+".init" && fl.isPkgInitEntryBlock(bid) {
		untouched = make(map[string]bool, fl.pl.pkg.NumGlobals())
		for gi := range fl.pl.pkg.NumGlobals() {
			g := fl.pl.pkg.Global(gi)
			if !g.External && !g.Weak && g.Sym != "" {
				untouched[g.Sym] = true
			}
		}
	}
	for vi := range nVals {
		w := gb.Value(vi)
		switch w.Op() {
		case goir.OpSelectN:
			if w.AuxInt() == 0 && w.NumArgs() > 0 {
				switch w.Arg(0).Op() {
				case goir.OpAlloc:
					if fl.allocElemType(w.Arg(0)).Size() <= maxStackSlotBytes {
						staticAllocs[w.ID()] = true
						allocDerived[w.ID()] = w.ID()
					}
				case goir.OpMapMake:
					freshStaticMaps[w.ID()] = true
				}
			}
			continue
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpConvert:
			if w.NumArgs() > 0 {
				if root, ok := allocDerived[w.ArgID(0)]; ok && staticAllocs[root] {
					allocDerived[w.ID()] = root
				}
			}
			continue
		case goir.OpLoad, goir.OpMemZero:
			continue
		case goir.OpStore:
			if w.NumArgs() < 2 {
				continue
			}
			if root, ok := allocDerived[w.ArgID(1)]; ok {
				delete(staticAllocs, root)
			}
			if freshStaticMaps[w.ArgID(1)] {
				delete(freshStaticMaps, w.ArgID(1))
			}
			if root, ok := allocDerived[w.ArgID(0)]; ok {
				if w.Arg(1).Type().HasPointers() && !fl.isStaticNonHeapWithAllocs(w.Arg(1), untouched, staticAllocs, 0) {
					delete(staticAllocs, root)
				}
				continue
			}
			if untouched != nil {
				if dstSym, ok := fl.rootGlobalSym(w.Arg(0)); ok {
					if untouched[dstSym] {
						if !w.Arg(1).Type().HasPointers() {
							// Scalar write leaves global pointer words static/zero.
						} else if fl.isStaticNonHeapWithAllocs(w.Arg(1), untouched, staticAllocs, 0) {
							fl.markFreshSkipWB(w.ID())
						} else {
							delete(untouched, dstSym)
						}
					} else {
						delete(untouched, dstSym)
					}
				}
			}
			continue
		case goir.OpMapAssign:
			// OpMapAssign(m, key, val) allocates/mutates only map m (never package
			// globals). If m is a fresh static-only map and val is provably
			// static/non-heap (including untouched pkg.init globals), elide WB.
			if w.NumArgs() >= 3 {
				mid := w.ArgID(0)
				if freshStaticMaps[w.ArgID(1)] {
					delete(freshStaticMaps, w.ArgID(1))
				}
				if freshStaticMaps[w.ArgID(2)] {
					delete(freshStaticMaps, w.ArgID(2))
				}
				if root, ok := allocDerived[w.ArgID(1)]; ok {
					delete(staticAllocs, root)
				}
				if root, ok := allocDerived[w.ArgID(2)]; ok {
					delete(staticAllocs, root)
				}
				if freshStaticMaps[mid] && w.Arg(2).Type().HasPointers() {
					if fl.isStaticNonHeapWithAllocs(w.Arg(2), untouched, staticAllocs, 0) {
						fl.markFreshSkipWB(w.ID())
					} else {
						delete(freshStaticMaps, mid)
					}
				}
			}
			continue
		}
		if untouched != nil && w.Op() != goir.OpMapMake && w.Op() != goir.OpHeapAlloc &&
			w.Op() != goir.OpSliceMake && !fl.isPureNoSafepointBeforeWB(w) {
			isForeignInit := w.Op() == goir.OpCall && w.NumArgs() == 0 &&
				strings.HasSuffix(w.SymName(), ".init") &&
				!strings.HasPrefix(w.SymName(), pkgPath+".") &&
				isSafeInitDepSkipPkg(pkgPath)
			if !isForeignInit {
				untouched = nil
			}
		}
		for ai := range w.NumArgs() {
			aid := w.ArgID(ai)
			if root, ok := allocDerived[aid]; ok {
				delete(staticAllocs, root)
			}
			if freshStaticMaps[aid] {
				delete(freshStaticMaps, aid)
			}
		}
	}

	// Pass 2: Coalesce / elide WBs on freshly allocated zeroed heap objects.
	type heapStoreRec struct {
		id          ssa.ValueID
		pLo         int64
		pHi         int64
		isSinglePtr bool
	}

	for vi := range nVals {
		allocV := gb.Value(vi)
		var (
			baseID   ssa.ValueID
			allocSz  int64
			isSlice  bool
			elemSz   int64
			sliceCap int64
		)
		switch allocV.Op() {
		case goir.OpHeapAlloc:
			allocT := fl.allocElemType(allocV)
			if allocV.HasFlag(goir.FlagNoScan) || !allocT.HasPointers() || allocT.Size() <= 0 {
				continue
			}
			allocSz = allocT.Size()
		case goir.OpSliceMake:
			if allocV.NumArgs() > 2 || fl.preAllocSlot[allocV.ID()] != ssa.NoValue || fl.fusedMakeSlice[allocV.ID()] {
				continue
			}
			elemT := fl.pl.pkg.Type(allocV.AuxType())
			if elemT.Kind() == goir.TypeSlice {
				elemT = elemT.Elem()
			}
			if !elemT.HasPointers() || elemT.Size() <= 0 {
				continue
			}
			capArg := allocV.Arg(0)
			if allocV.NumArgs() >= 2 {
				capArg = allocV.Arg(1)
			}
			if capArg.Op() != goir.OpConstInt || capArg.AuxInt() <= 0 {
				continue
			}
			isSlice = true
			elemSz = elemT.Size()
			sliceCap = capArg.AuxInt()
			allocSz = sliceCap * elemSz
		default:
			continue
		}

		// Locate the data projection (OpSelectN(0)) if tuple-valued.
		scanStart := vi + 1
		if allocV.Type().IsTuple() {
			baseID = ssa.NoValue
			for k := vi + 1; k < nVals && k <= vi+3; k++ {
				cand := gb.Value(k)
				if cand.Op() == goir.OpSelectN && cand.AuxInt() == 0 && cand.NumArgs() > 0 && cand.ArgID(0) == allocV.ID() {
					baseID = cand.ID()
					scanStart = k + 1
					break
				}
			}
			if baseID == ssa.NoValue {
				continue
			}
		} else {
			baseID = allocV.ID()
		}

		derivedOff := make(map[ssa.ValueID]int64, 8)
		if !isSlice {
			derivedOff[baseID] = 0
		}
		var written []byteSpan
		var zeroWBStores []ssa.ValueID
		var heapStores []heapStoreRec

		usesTracked := func(w goir.Value, skipArg int) bool {
			for ai := range w.NumArgs() {
				if ai == skipArg {
					continue
				}
				aid := w.ArgID(ai)
				if aid == baseID {
					return true
				}
				if _, ok := derivedOff[aid]; ok {
					return true
				}
			}
			return false
		}

		for j := scanStart; j < nVals; j++ {
			w := gb.Value(j)
			switch w.Op() {
			case goir.OpFieldAddr:
				if w.NumArgs() == 0 {
					continue
				}
				if baseOff, ok := derivedOff[w.ArgID(0)]; ok {
					argT := w.Arg(0).Type()
					fIdx := int(w.AuxInt())
					if argT.Kind() == goir.TypePointer {
						elem := argT.Elem()
						if elem.Kind() == goir.TypeStruct && fIdx >= 0 && fIdx < elem.NumFields() {
							off := baseOff + elem.Field(fIdx).Offset
							if off >= 0 && off <= allocSz {
								derivedOff[w.ID()] = off
								continue
							}
						}
					}
					goto doneScan
				}
			case goir.OpSlicePtr:
				if isSlice && w.NumArgs() > 0 && w.ArgID(0) == baseID {
					derivedOff[w.ID()] = 0
					continue
				}
			case goir.OpIndexAddr:
				if w.NumArgs() < 2 {
					continue
				}
				if isSlice && w.ArgID(0) == baseID {
					if idxV := w.Arg(1); idxV.Op() == goir.OpConstInt && idxV.AuxInt() >= 0 && idxV.AuxInt() < sliceCap {
						derivedOff[w.ID()] = idxV.AuxInt() * elemSz
						continue
					}
					goto doneScan
				}
				if baseOff, ok := derivedOff[w.ArgID(0)]; ok {
					idxV := w.Arg(1)
					argT := w.Arg(0).Type()
					if idxV.Op() == goir.OpConstInt && idxV.AuxInt() >= 0 && argT.Kind() == goir.TypePointer {
						stride := int64(0)
						if w.Type().Kind() == goir.TypePointer {
							stride = w.Type().Elem().Size()
						} else if argT.Elem().Kind() == goir.TypeArray {
							stride = argT.Elem().Elem().Size()
						}
						off := baseOff + idxV.AuxInt()*stride
						if stride >= 0 && off >= 0 && off <= allocSz {
							derivedOff[w.ID()] = off
							continue
						}
					}
					goto doneScan
				}
			case goir.OpConvert:
				if w.NumArgs() > 0 {
					if baseOff, ok := derivedOff[w.ArgID(0)]; ok {
						sk, dk := w.Arg(0).Type().Kind(), w.Type().Kind()
						if (sk == goir.TypePointer || sk == goir.TypeUnsafePtr) &&
							(dk == goir.TypePointer || dk == goir.TypeUnsafePtr) {
							derivedOff[w.ID()] = baseOff
							continue
						}
						goto doneScan
					}
				}
			case goir.OpStore:
				if w.NumArgs() < 2 {
					goto doneScan
				}
				// Stop immediately if the fresh allocation escapes as a stored value.
				if usesTracked(w, 0) {
					goto doneScan
				}
				if off, ok := derivedOff[w.ArgID(0)]; ok {
					valT := w.Arg(1).Type()
					sz := valT.Size()
					if sz <= 0 {
						continue
					}
					if off < 0 || off+sz > allocSz || spansOverlap(written, off, off+sz) {
						goto doneScan
					}
					written = append(written, byteSpan{lo: off, hi: off + sz})
					if valT.HasPointers() {
						if fl.isStaticNonHeapWithAllocs(w.Arg(1), nil, staticAllocs, 0) {
							zeroWBStores = append(zeroWBStores, w.ID())
						} else {
							pLo, pHi := off, off+sz
							singlePtr := isSingleGoPtrKind(valT)
							if !singlePtr && !isLargeAggregate(valT) {
								if leafOff, _, ok := fl.tl.singlePtrLeaf(valT); ok {
									singlePtr = true
									pLo = off + leafOff
									pHi = pLo + fl.tl.wordSize
								}
							}
							heapStores = append(heapStores, heapStoreRec{
								id:          w.ID(),
								pLo:         pLo,
								pHi:         pHi,
								isSinglePtr: singlePtr,
							})
						}
					}
					continue
				}
				// Store to an unrelated destination cannot alias unescaped baseID.
				continue
			}

			if usesTracked(w, -1) || !fl.isPureNoSafepointBeforeWB(w) {
				goto doneScan
			}
		}

	doneScan:
		for _, sid := range zeroWBStores {
			fl.markFreshSkipWB(sid)
		}
		if len(heapStores) == 1 {
			if !heapStores[0].isSinglePtr {
				fl.markFreshPostOnlyWB(heapStores[0].id)
			}
		} else if len(heapStores) >= 2 {
			minOff := heapStores[0].pLo
			maxEnd := heapStores[0].pHi
			for _, hs := range heapStores[1:] {
				if hs.pLo < minOff {
					minOff = hs.pLo
				}
				if hs.pHi > maxEnd {
					maxEnd = hs.pHi
				}
			}
			for _, hs := range heapStores {
				fl.markFreshSkipWB(hs.id)
			}
			lastID := heapStores[len(heapStores)-1].id
			if fl.freshRangeFlush == nil {
				fl.freshRangeFlush = make(map[ssa.ValueID]freshRangeWB)
			}
			fl.freshRangeFlush[lastID] = freshRangeWB{
				baseGoID: baseID,
				isSlice:  isSlice,
				off:      minOff,
				size:     maxEnd - minOff,
			}
		}
	}
}

func (fl *funcLowerer) markFreshSkipWB(id ssa.ValueID) {
	if fl.freshSkipWB == nil {
		fl.freshSkipWB = make(map[ssa.ValueID]bool)
	}
	fl.freshSkipWB[id] = true
}

func (fl *funcLowerer) markFreshPostOnlyWB(id ssa.ValueID) {
	if fl.freshPostOnlyWB == nil {
		fl.freshPostOnlyWB = make(map[ssa.ValueID]bool)
	}
	fl.freshPostOnlyWB[id] = true
}

func (fl *funcLowerer) emitFreshRangeWB(dstPtr ssa.ValueID, off, size int64) {
	if size <= 0 {
		return
	}
	base := dstPtr
	if off > 0 {
		base = fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, off, "", dstPtr)
	}
	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, size, "")
	wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", base, szVal)
	fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
}

func (fl *funcLowerer) emitLoweredStore(v goir.Value, dstPtr, srcVal ssa.ValueID, valT goir.Type, align int64) {
	if fl.freshSkipWB[v.ID()] {
		if isLargeAggregate(valT) {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
		}
		if flush, ok := fl.freshRangeFlush[v.ID()]; ok {
			base := fl.getVal(flush.baseGoID)
			if flush.isSlice {
				base = fl.sliceBasePtr(base)
			}
			fl.emitFreshRangeWB(base, flush.off, flush.size)
		}
		return
	}
	if fl.freshPostOnlyWB[v.ID()] {
		if isLargeAggregate(valT) {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
		}
		fl.emitFreshRangeWB(dstPtr, 0, valT.Size())
		return
	}
	fl.emitHeapStoreWithBarrier(dstPtr, srcVal, valT, align)
}

func (fl *funcLowerer) isPkgInitEntryBlock(bid ssa.BlockID) bool {
	if bid == 0 {
		return true
	}
	b0 := fl.goFn.BlockAt(0)
	if b0.Kind() != goir.BlockIf || b0.NumSuccs() != 2 {
		return false
	}
	if b0.Succ(0) != bid && b0.Succ(1) != bid {
		return false
	}
	if fl.goFn.Block(bid).NumPreds() != 1 {
		return false
	}
	for vi := range b0.NumValues() {
		switch b0.Value(vi).Op() {
		case goir.OpInitMem, goir.OpGlobalAddr, goir.OpLoad, goir.OpSelectN,
			goir.OpConstInt, goir.OpConstZero, goir.OpConstNil,
			goir.OpCmpEQ, goir.OpCmpNE, goir.OpNot, goir.OpConvert:
		default:
			return false
		}
	}
	return true
}

func isSafeInitDepSkipPkg(pkgPath string) bool {
	switch pkgPath {
	case "runtime", "sync", "os", "syscall", "time", "reflect", "net":
		return false
	}
	return !strings.HasPrefix(pkgPath, "internal/") && !strings.HasPrefix(pkgPath, "runtime/")
}

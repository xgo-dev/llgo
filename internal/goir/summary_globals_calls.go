package goir

import (
	"cmp"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func emitCandidateImmutableGlobals(
	p *Package,
	raw *RawSummary,
	defGlobals map[string]*defGlobalInfo,
	internalBySym map[string]Global,
	usedInternalAddr map[string]bool,
) {
	var imm []ImmutableGlobalBinding
	ws := p.AddrSize()
	for g, di := range defGlobals {
		if di.disqualified {
			continue
		}
		switch di.kind {
		case globalTrackIface:
			if di.storeCount == 0 {
				if di.glob.RelocsLen() >= 1 {
					for ri := range di.glob.RelocsLen() {
						r := di.glob.Reloc(ri)
						if r.Offset == 0 && r.Addend == 0 &&
							(r.Kind == GlobalRelocITab || r.Kind == GlobalRelocTypeDesc) &&
							r.TypeID != 0 && p.validTypeID(r.TypeID) {
							if srcT := p.Type(r.TypeID); srcT.Valid() && srcT.Kind() != TypeInterface {
								imm = append(imm, ImmutableGlobalBinding{
									Sym:       g,
									Kind:      ImmutableGlobalIfaceConcrete,
									IsIface:   true,
									StaticSym: srcT.String(),
								})
							}
							break
						}
					}
					continue
				}
				if allDataZero(di.glob, 0, int64(di.glob.DataLen())) {
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil, IsIface: true})
				}
			} else if di.storeCount == 1 {
				if di.staticNil {
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil, IsIface: true})
				} else if di.staticIfaceRecv != "" {
					imm = append(imm, ImmutableGlobalBinding{
						Sym:       g,
						Kind:      ImmutableGlobalIfaceConcrete,
						IsIface:   true,
						StaticSym: di.staticIfaceRecv,
					})
				}
			}
		case globalTrackFunc:
			if di.storeCount == 0 || di.storeCount > 1 {
				if !allDataZero(di.glob, 0, int64(di.glob.DataLen())) {
					continue
				}
				if di.glob.RelocsLen() == 0 {
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil})
				} else if di.glob.RelocsLen() == 1 {
					r := di.glob.Reloc(0)
					if r.Kind == GlobalRelocFuncVal && r.Offset == 0 && r.Addend == 0 && r.Sym != "" {
						imm = append(imm, ImmutableGlobalBinding{
							Sym:       g,
							Kind:      ImmutableGlobalFunc,
							StaticSym: r.Sym,
						})
					}
				}
			} else if di.storeCount == 1 {
				switch {
				case di.staticNil:
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil})
				case di.staticTarget != "":
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalFunc, StaticSym: di.staticTarget})
				case di.hasFactory:
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalFactory, FactoryEdge: di.factoryEdge})
				}
			}
		case globalTrackFuncArray:
			if syms, ok := extractStaticFuncRelocSet(di.glob); ok {
				if len(syms) == 0 {
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil})
				} else {
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalFuncSet, StaticSyms: syms})
				}
			}
		case globalTrackFuncSlice:
			if di.glob.RelocsLen() == 0 {
				if allDataZero(di.glob, 0, int64(di.glob.DataLen())) {
					imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil})
				}
			} else if di.glob.RelocsLen() == 1 {
				r := di.glob.Reloc(0)
				if r.Kind == GlobalRelocAddr && r.Offset == 0 && r.Addend == 0 && r.Sym != "" {
					if r.Sym == "runtime.zerobase" {
						imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil})
					} else if bg, okB := internalBySym[r.Sym]; okB && !usedInternalAddr[r.Sym] {
						if syms, okS := extractStaticFuncRelocSet(bg); okS {
							if len(syms) == 0 {
								imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalNil})
							} else {
								imm = append(imm, ImmutableGlobalBinding{Sym: g, Kind: ImmutableGlobalFuncSet, StaticSyms: syms})
							}
						}
					}
				}
			}
		case globalTrackFuncStruct:
			for fi := range di.elemType.NumFields() {
				if di.elemType.FieldType(fi).Kind() != TypeFunc {
					continue
				}
				off := di.elemType.Field(fi).Offset
				if !allDataZero(di.glob, off, off+ws) {
					continue
				}
				var match *GlobalReloc
				bad := false
				for ri := range di.glob.RelocsLen() {
					r := di.glob.Reloc(ri)
					if r.Offset+ws <= off || r.Offset >= off+ws {
						continue
					}
					if match == nil && r.Offset == off && r.Addend == 0 && r.Kind == GlobalRelocFuncVal && r.Sym != "" {
						rc := r
						match = &rc
					} else {
						bad = true
						break
					}
				}
				if bad {
					continue
				}
				slotSym := g + "#" + strconv.Itoa(fi)
				if match == nil {
					imm = append(imm, ImmutableGlobalBinding{Sym: slotSym, Kind: ImmutableGlobalNil})
				} else {
					imm = append(imm, ImmutableGlobalBinding{
						Sym:       slotSym,
						Kind:      ImmutableGlobalFunc,
						StaticSym: match.Sym,
					})
				}
			}
		}
	}
	if len(imm) > 0 {
		slices.SortFunc(imm, func(a, b ImmutableGlobalBinding) int {
			return cmp.Compare(a.Sym, b.Sym)
		})
		raw.ImmutableGlobals = imm
	}
}

func analyzeGlobalFuncCalls(
	p *Package,
	raw *RawSummary,
	fnBySym map[string]Func,
	fsIdx map[string]int,
	resolvedIndirect map[string]map[ssa.ValueID]bool,
) {
	pkgPath := p.PkgPath()
	for sym, f := range fnBySym {
		if rtcontract.IsNonSuspendingRuntimeIndirect(pkgPath, sym) {
			continue
		}
		idx, ok := fsIdx[sym]
		if !ok {
			continue
		}
		gFuncAddr := make(map[ssa.ValueID]string)
		gArrAddr := make(map[ssa.ValueID]string)
		gSliceAddr := make(map[ssa.ValueID]string)
		gStructAddr := make(map[ssa.ValueID]string)
		sliceVals := make(map[ssa.ValueID]string)
		slicePtrs := make(map[ssa.ValueID]string)
		structVals := make(map[ssa.ValueID]string)
		loadedFrom := make(map[ssa.ValueID]string)

		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() != OpGlobalAddr {
					continue
				}
				g := v.SymName()
				t := v.Type()
				if !isTrackableGlobalSym(g) || !t.Valid() || t.Kind() != TypePointer {
					continue
				}
				switch classifyGlobalElemType(t.Elem()) {
				case globalTrackFunc:
					gFuncAddr[v.ID()] = g
				case globalTrackFuncArray:
					gArrAddr[v.ID()] = g
				case globalTrackFuncSlice:
					gSliceAddr[v.ID()] = g
				case globalTrackFuncStruct:
					gStructAddr[v.ID()] = g
				}
			}
		}
		if len(gFuncAddr) == 0 && len(gArrAddr) == 0 && len(gSliceAddr) == 0 && len(gStructAddr) == 0 {
			continue
		}
		for changed := true; changed; {
			changed = false
			for bi := range f.NumBlocks() {
				blk := f.BlockAt(bi)
				for vi := range blk.NumValues() {
					v := f.Value(blk.ValueID(vi))
					vid := v.ID()
					switch v.Op() {
					case OpLoad:
						if v.NumArgs() >= 1 {
							a0 := v.ArgID(0)
							if g, okG := gFuncAddr[a0]; okG && loadedFrom[vid] == "" {
								loadedFrom[vid] = g
								changed = true
							} else if g, okG := gSliceAddr[a0]; okG && sliceVals[vid] == "" {
								sliceVals[vid] = g
								changed = true
							} else if g, okG := gStructAddr[a0]; okG && structVals[vid] == "" {
								structVals[vid] = g
								changed = true
							}
						}
					case OpSliceSub:
						if v.NumArgs() >= 1 && sliceVals[vid] == "" {
							if g, okG := gArrAddr[v.ArgID(0)]; okG {
								sliceVals[vid] = g
								changed = true
							} else if g, okG := sliceVals[v.ArgID(0)]; okG {
								sliceVals[vid] = g
								changed = true
							}
						}
					case OpPhi:
						if sliceVals[vid] == "" && v.Type().Kind() == TypeSlice {
							for ai := range v.NumArgs() {
								if g, okG := sliceVals[v.ArgID(ai)]; okG {
									sliceVals[vid] = g
									changed = true
									break
								}
							}
						}
					case OpSlicePtr:
						if v.NumArgs() >= 1 && slicePtrs[vid] == "" {
							if g, okG := sliceVals[v.ArgID(0)]; okG {
								slicePtrs[vid] = g
								changed = true
							}
						}
					case OpIndexAddr, OpPtrAdd:
						if v.NumArgs() >= 1 && gFuncAddr[vid] == "" {
							a0 := v.ArgID(0)
							if g, okG := gArrAddr[a0]; okG {
								gFuncAddr[vid] = g
								changed = true
							} else if g, okG := slicePtrs[a0]; okG {
								gFuncAddr[vid] = g
								changed = true
							} else if g, okG := gFuncAddr[a0]; okG {
								gFuncAddr[vid] = g
								changed = true
							}
						}
					case OpFieldAddr:
						if v.NumArgs() >= 1 && v.AuxInt() >= 0 && v.AuxInt() < 65534 && gFuncAddr[vid] == "" {
							if g, okG := gStructAddr[v.ArgID(0)]; okG {
								et := v.Arg(0).Type().Elem()
								fi := int(v.AuxInt())
								if fi < et.NumFields() && et.FieldType(fi).Kind() == TypeFunc {
									gFuncAddr[vid] = g + "#" + strconv.Itoa(fi)
									changed = true
								}
							}
						}
					case OpSelectN:
						if !v.IsMemory() && v.NumArgs() == 1 && v.AuxInt() >= 0 && v.AuxInt() < 65534 && loadedFrom[vid] == "" {
							if g, okG := structVals[v.ArgID(0)]; okG && v.Type().Kind() == TypeFunc {
								loadedFrom[vid] = g + "#" + strconv.Itoa(int(v.AuxInt()))
								changed = true
							}
						}
					case OpConvert:
						if v.NumArgs() == 1 && v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc && loadedFrom[vid] == "" {
							if g, okG := loadedFrom[v.ArgID(0)]; okG {
								loadedFrom[vid] = g
								changed = true
							}
						} else if v.NumArgs() == 1 && v.Type().Kind() == TypeSlice && sliceVals[vid] == "" {
							if g, okG := sliceVals[v.ArgID(0)]; okG {
								sliceVals[vid] = g
								changed = true
							}
						}
					}
				}
			}
		}
		if len(loadedFrom) == 0 {
			continue
		}
		var globalCalls []GlobalFuncCall
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() != OpCallIndirect || v.HasFlag(FlagDirectCall) || v.NumArgs() == 0 {
					continue
				}
				g := loadedFrom[v.ArgID(0)]
				if g == "" {
					continue
				}
				sk := CanonicalFuncSigKey(v.Arg(0).Type())
				if sk == "" {
					continue
				}
				if resolvedIndirect[sym] == nil {
					resolvedIndirect[sym] = make(map[ssa.ValueID]bool)
				}
				resolvedIndirect[sym][v.ID()] = true
				globalCalls = append(globalCalls, GlobalFuncCall{
					GlobalSym: g,
					SigKey:    sk,
					CallArgs:  buildIndirectCallArgsEdge(p, f, v, sk, &raw.IfaceMethodSets),
				})
			}
		}
		if len(globalCalls) > 0 {
			raw.Funcs[idx].GlobalFuncCalls = sortAndCompactGlobalFuncCalls(globalCalls)
		}
	}
}

func extractFreshFuncSliceStores(
	p *Package,
	f Func,
	slotKey string,
	sliceVal Value,
	storeID ssa.ValueID,
	ifaceMethodSets *map[string][]string,
) ([]FuncSlotStore, bool) {
	if !f.Valid() || !sliceVal.Valid() {
		return nil, false
	}
	var rootID ssa.ValueID
	var sliceValID ssa.ValueID
	ptrIDs := make(map[ssa.ValueID]bool, 4)
	if sliceVal.Op() == OpSelectN && !sliceVal.IsMemory() && sliceVal.AuxInt() == 0 && sliceVal.NumArgs() == 1 && sliceVal.Arg(0).Op() == OpSliceMake {
		rootID = sliceVal.ArgID(0)
		sliceValID = sliceVal.ID()
	} else if sliceVal.Op() == OpSliceSub && sliceVal.NumArgs() >= 1 {
		base := sliceVal.Arg(0)
		if base.Op() == OpSelectN && !base.IsMemory() && base.AuxInt() == 0 && base.NumArgs() == 1 &&
			(base.Arg(0).Op() == OpAlloc || base.Arg(0).Op() == OpHeapAlloc) {
			al := base.Arg(0)
			if p != nil && p.validTypeID(al.AuxType()) {
				at := p.Type(al.AuxType())
				if at.Kind() == TypeArray && at.Elem().Kind() == TypeFunc {
					rootID = al.ID()
					sliceValID = sliceVal.ID()
					ptrIDs[base.ID()] = true
				}
			}
		}
	}
	if rootID == ssa.NoValue {
		return nil, false
	}
	elemPtrIDs := make(map[ssa.ValueID]bool, 8)
	var stores []FuncSlotStore
	storeUseCount := 0
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			usesRoot, usesSlice, usesPtr, usesElem := false, false, false, false
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if aid == rootID {
					usesRoot = true
				}
				if aid == sliceValID {
					usesSlice = true
				}
				if ptrIDs[aid] {
					usesPtr = true
				}
				if elemPtrIDs[aid] {
					usesElem = true
				}
			}
			if !usesRoot && !usesSlice && !usesPtr && !usesElem {
				continue
			}
			switch v.Op() {
			case OpSelectN:
				if usesRoot && v.NumArgs() == 1 && v.ArgID(0) == rootID && (v.IsMemory() || v.AuxInt() == 0) {
					continue
				}
				return nil, false
			case OpSliceSub:
				if v.ID() == sliceValID {
					continue
				}
				return nil, false
			case OpSlicePtr:
				if usesSlice && !usesRoot && !usesPtr && !usesElem && v.NumArgs() == 1 && v.ArgID(0) == sliceValID {
					ptrIDs[v.ID()] = true
					continue
				}
				return nil, false
			case OpIndexAddr, OpPtrAdd:
				if (usesPtr || usesElem) && !usesRoot && !usesSlice && v.NumArgs() >= 1 && (ptrIDs[v.ArgID(0)] || elemPtrIDs[v.ArgID(0)]) {
					elemPtrIDs[v.ID()] = true
					continue
				}
				return nil, false
			case OpMemZero:
				if usesPtr && !usesRoot && !usesSlice && !usesElem && v.NumArgs() >= 1 && ptrIDs[v.ArgID(0)] {
					continue
				}
				return nil, false
			case OpStore:
				if v.ID() == storeID && usesSlice && !usesRoot && !usesPtr && !usesElem && v.NumArgs() >= 2 && v.ArgID(1) == sliceValID {
					storeUseCount++
					continue
				}
				if usesElem && !usesRoot && !usesSlice && !usesPtr && v.NumArgs() >= 2 && elemPtrIDs[v.ArgID(0)] {
					st, okSt := buildFuncSlotStore(p, f, slotKey, v.Arg(1), ifaceMethodSets)
					if !okSt {
						return nil, false
					}
					stores = append(stores, st)
					continue
				}
				return nil, false
			default:
				return nil, false
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if cid == rootID || cid == sliceValID || ptrIDs[cid] || elemPtrIDs[cid] {
				return nil, false
			}
		}
	}
	if storeUseCount != 1 {
		return nil, false
	}
	return stores, true
}

func buildFuncSlotStore(p *Package, f Func, slotKey string, val Value, ifaceMethodSets *map[string][]string) (FuncSlotStore, bool) {
	sym, isParam, pIdx, isNil := resolveLocalFuncVal(val)
	switch {
	case sym != "":
		return FuncSlotStore{SlotKey: slotKey, Kind: FuncStoreStatic, TargetSym: sym}, true
	case isNil:
		return FuncSlotStore{SlotKey: slotKey, Kind: FuncStoreStatic, TargetSym: ""}, true
	case isParam:
		return FuncSlotStore{SlotKey: slotKey, Kind: FuncStoreParam, ParamIdx: uint8(pIdx)}, true
	}
	if fCall := unwrapSimpleCopy(val); fCall.Valid() && fCall.Op() == OpCall && fCall.SymName() != "" {
		return FuncSlotStore{
			SlotKey:     slotKey,
			Kind:        FuncStoreFactory,
			FactoryEdge: buildCallEdgeAlways(p, f, fCall, ifaceMethodSets),
		}, true
	}
	return FuncSlotStore{}, false
}

func allDataZero(g Global, start, end int64) bool {
	n := int64(g.DataLen())
	if n == 0 {
		return true
	}
	if start < 0 {
		start = 0
	}
	if end > n {
		end = n
	}
	for i := start; i < end; i++ {
		if g.DataByte(int(i)) != 0 {
			return false
		}
	}
	return true
}

func extractStaticFuncRelocSet(g Global) ([]string, bool) {
	if !allDataZero(g, 0, int64(g.DataLen())) {
		return nil, false
	}
	if g.RelocsLen() == 0 {
		return nil, true
	}
	syms := make([]string, 0, g.RelocsLen())
	for ri := range g.RelocsLen() {
		r := g.Reloc(ri)
		if r.Kind != GlobalRelocFuncVal || r.Addend != 0 || r.Sym == "" {
			return nil, false
		}
		syms = append(syms, r.Sym)
	}
	slices.Sort(syms)
	return slices.Compact(syms), true
}

func recordInitFuncGlobalStore(p *Package, f Func, g string, v Value, ai int, di *defGlobalInfo, ifaceMethodSets *map[string][]string) {
	if v.Op() != OpStore || ai != 0 || v.NumArgs() < 2 {
		di.disqualified = true
		return
	}
	di.storeCount++
	st, okSt := buildFuncSlotStore(p, f, g, v.Arg(1), ifaceMethodSets)
	if !okSt {
		di.disqualified = true
		return
	}
	if di.storeCount == 1 {
		switch st.Kind {
		case FuncStoreStatic:
			if st.TargetSym == "" {
				di.staticNil = true
			} else {
				di.staticTarget = st.TargetSym
			}
		case FuncStoreFactory:
			di.hasFactory = true
			di.factoryEdge = st.FactoryEdge
		default:
			di.initStores = append(di.initStores, st)
		}
		return
	}
	if len(di.initStores) == 0 {
		switch {
		case di.staticNil:
			di.initStores = append(di.initStores, FuncSlotStore{SlotKey: g, Kind: FuncStoreStatic})
		case di.staticTarget != "":
			di.initStores = append(di.initStores, FuncSlotStore{SlotKey: g, Kind: FuncStoreStatic, TargetSym: di.staticTarget})
		case di.hasFactory:
			di.initStores = append(di.initStores, FuncSlotStore{SlotKey: g, Kind: FuncStoreFactory, FactoryEdge: di.factoryEdge})
		}
	}
	di.initStores = append(di.initStores, st)
}

func recordInitIfaceGlobalStore(p *Package, v Value, ai int, di *defGlobalInfo) {
	if v.Op() != OpStore || ai != 0 || v.NumArgs() < 2 {
		di.disqualified = true
		return
	}
	di.storeCount++
	if di.storeCount > 1 {
		di.disqualified = true
		return
	}
	iv := unwrapSimpleCopy(v.Arg(1))
	for iv.Valid() {
		if iv.Op() == OpSelectN && !iv.IsMemory() && iv.AuxInt() == 0 && iv.NumArgs() == 1 && iv.Arg(0).Op() == OpMakeIface {
			iv = iv.Arg(0)
			continue
		}
		if iv.Op() == OpConvert && iv.NumArgs() == 1 && iv.Arg(0).Type().Kind() == TypeInterface {
			iv = iv.Arg(0)
			continue
		}
		break
	}
	if iv.Valid() && (iv.Op() == OpConstNil || iv.Op() == OpConstZero) {
		di.staticNil = true
	} else if iv.Valid() && iv.Op() == OpMakeIface && p.validTypeID(iv.AuxType()) {
		srcT := p.Type(iv.AuxType())
		if srcT.Valid() && srcT.Kind() != TypeInterface && srcT.String() != "" {
			di.staticIfaceRecv = srcT.String()
		} else {
			di.disqualified = true
		}
	} else {
		di.disqualified = true
	}
}

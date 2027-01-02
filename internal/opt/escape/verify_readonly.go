package escape

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isNonEscapingAllocRoot(v goir.Value) bool {
	switch v.Op() {
	case goir.OpAlloc:
		return true
	case goir.OpHeapAlloc:
		return v.HasFlag(goir.FlagCrossSuspend)
	case goir.OpSliceMake, goir.OpMakeIface, goir.OpMakeClosure:
		return v.HasFlag(goir.FlagDStack | goir.FlagCrossSuspend | goir.FlagDStackSlot)
	case goir.OpMapMake:
		return v.HasFlag(goir.FlagStackMap)
	case goir.OpConvert:
		return (isStringToBytes(v) || isBytesToString(v)) &&
			v.HasFlag(goir.FlagDStack|goir.FlagStackBuf|goir.FlagCrossSuspend|goir.FlagDStackSlot)
	}
	return false
}

func dstackSlotPtrArg(v goir.Value) (ssa.ValueID, bool) {
	if !v.HasFlag(goir.FlagDStackSlot) {
		return ssa.NoValue, false
	}
	switch v.Op() {
	case goir.OpMakeClosure:
		if v.NumArgs() >= 2 {
			return v.ArgID(v.NumArgs() - 1), true
		}
	case goir.OpMakeIface, goir.OpConvert:
		if v.NumArgs() == 2 {
			return v.ArgID(1), true
		}
	case goir.OpSliceMake:
		if v.NumArgs() == 3 {
			return v.ArgID(0), true
		}
	}
	return ssa.NoValue, false
}

func verifyNoScanFlag(pkg *goir.Package, fn goir.Func, v goir.Value) error {
	if !v.HasFlag(goir.FlagNoScan) {
		return nil
	}
	switch v.Op() {
	case goir.OpAlloc, goir.OpHeapAlloc:
		if t := allocElemType(pkg, v); t.Valid() && t.HasPointers() {
			return fmt.Errorf("escape verify: %s %s (%s) sets FlagNoScan on pointer-bearing type %s",
				fn.Sym(), v.ID(), v.Op(), t)
		}
	case goir.OpSliceMake:
		st := resultDataType(v)
		var elemT goir.Type
		if st.Valid() && st.Kind() == goir.TypeSlice {
			elemT = st.Elem()
		} else if v.AuxType() != 0 {
			t := pkg.Type(v.AuxType())
			if t.Kind() == goir.TypeSlice {
				elemT = t.Elem()
			} else {
				elemT = t
			}
		}
		if elemT.Valid() && elemT.HasPointers() {
			return fmt.Errorf("escape verify: %s %s (OpSliceMake) sets FlagNoScan on pointer-bearing elem %s",
				fn.Sym(), v.ID(), elemT)
		}
	case goir.OpMapMake:
		mt := resultDataType(v)
		if (!mt.Valid() || mt.Kind() != goir.TypeMap) && v.AuxType() != 0 {
			mt = pkg.Type(v.AuxType())
		}
		if mt.Valid() && mt.Kind() == goir.TypeMap && (mt.Key().HasPointers() || mt.Elem().HasPointers()) {
			return fmt.Errorf("escape verify: %s %s (OpMapMake) sets FlagNoScan on pointer-bearing map %s",
				fn.Sym(), v.ID(), mt)
		}
	case goir.OpMakeIface:
		var ct goir.Type
		if v.AuxType() != 0 {
			ct = pkg.Type(v.AuxType())
		} else if v.NumArgs() > 0 {
			ct = v.Arg(0).Type()
		}
		if ct.Valid() && ct.HasPointers() {
			return fmt.Errorf("escape verify: %s %s (OpMakeIface) sets FlagNoScan on pointer-bearing concrete type %s",
				fn.Sym(), v.ID(), ct)
		}
	case goir.OpMakeClosure:
		for ai := range v.NumArgs() {
			if slotID, ok := dstackSlotPtrArg(v); ok && v.ArgID(ai) == slotID {
				continue
			}
			if v.Arg(ai).Type().HasPointers() {
				return fmt.Errorf("escape verify: %s %s (OpMakeClosure) sets FlagNoScan with pointer-bearing capture arg[%d]",
					fn.Sym(), v.ID(), ai)
			}
		}
	}
	return nil
}

type cachedStoreRoots struct {
	roots   []ssa.ValueID
	sinkEsc bool
	cached  bool
}

type storeRootsCache struct {
	fn      goir.Func
	entries []cachedStoreRoots
}

func newStoreRootsCache(fn goir.Func) *storeRootsCache {
	return &storeRootsCache{
		fn:      fn,
		entries: make([]cachedStoreRoots, fn.NumValues()),
	}
}

func (c *storeRootsCache) get(id ssa.ValueID) ([]ssa.ValueID, bool) {
	if id == ssa.NoValue || int(id) >= len(c.entries) {
		return nil, true
	}
	e := &c.entries[id]
	if !e.cached {
		e.roots, e.sinkEsc = resolveStoreRoots(c.fn, id)
		e.cached = true
	}
	return e.roots, e.sinkEsc
}

func verifyLocalStoreTarget(fn goir.Func, vid, dst, val ssa.ValueID, isNonEscRoot []bool, rootsCache *storeRootsCache) error {
	roots, sinkEsc := rootsCache.get(dst)
	if sinkEsc {
		return fmt.Errorf("escape verify: %s %s stores non-escaping stack/dstack pointer %s into escaping target %s",
			fn.Sym(), vid, val, dst)
	}
	for _, r := range roots {
		if !isNonEscRoot[r] {
			return fmt.Errorf("escape verify: %s %s stores non-escaping stack/dstack pointer %s into heap root %s (%s)",
				fn.Sym(), vid, val, r, fn.Value(r).Op())
		}
	}
	return nil
}

func verifyCallSummary(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	ov *pkgEscapeOverlay,
) (ipa.EscapeSummary, int) {
	switch v.Op() {
	case goir.OpCall:
		if ov != nil {
			return ov.lookupEscape(v.SymName()), 0
		}
		return lookupFuncFacts(pkg, facts, specFacts, v.SymName()).Escape(), 0
	case goir.OpIfaceCall:
		return facts.IfaceSlotForPkg(pkg.PkgPath(), goir.IfaceCallSlotKey(v)).Escape(), 0
	case goir.OpCallIndirect:
		if v.NumArgs() >= 1 {
			if cSym, _, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
				if ov != nil {
					return ov.lookupEscape(cSym), 1
				}
				return lookupFuncFacts(pkg, facts, specFacts, cSym).Escape(), 1
			}
		}
		return ipa.EscapeSummary{}, 1
	}
	return ipa.EscapeSummary{}, 0
}

func verifyDeferPushSink(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	st *allocVerifyState,
	staticDeferNoSusp bool,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) error {
	if staticDeferNoSusp {
		sym := v.SymName()
		argOff := 0
		if sym == "" && v.NumArgs() >= 1 {
			if cSym, _, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
				sym = cSym
				argOff = 1
			}
		} else if sym != "" && v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == goir.TypeFunc {
			if callee := pkg.Func(sym); callee.Valid() && callee.Sig().NumParams() == v.NumArgs()-1 {
				argOff = 1
			}
		}
		if sym != "" {
			es := lookupFuncFacts(pkg, facts, specFacts, sym).Escape()
			if es.Known() {
				for ai := argOff; ai < v.NumArgs(); ai++ {
					if st.taint[v.ArgID(ai)] && es.ParamEscapes(ai-argOff) {
						return fmt.Errorf("escape verify: %s %s escapes non-escaping pointer %s via static OpDeferPush %s",
							fn.Sym(), v.ID(), v.ArgID(ai), sym)
					}
				}
				return nil
			}
		}
	}
	for ai := range v.NumArgs() {
		if st.taint[v.ArgID(ai)] {
			return fmt.Errorf("escape verify: %s %s escapes non-escaping pointer %s via OpDeferPush",
				fn.Sym(), v.ID(), v.ArgID(ai))
		}
	}
	return nil
}

func verifyCallEscapeSink(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	st *allocVerifyState,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	ov *pkgEscapeOverlay,
) error {
	vid := v.ID()
	switch v.Op() {
	case goir.OpCall:
		calleeSym := v.SymName()
		if calleeSym == "internal/abi.NoEscape" ||
			facts.IsPrunedReflectCall(pkg.PkgPath(), calleeSym) ||
			facts.IsPrunedInitHelperCall(pkg.PkgPath(), calleeSym) {
			return nil
		}
		callee := pkg.Func(calleeSym)
		if callee.Valid() && callee.HasUintptrEscapes() {
			for ai := range v.NumArgs() {
				if st.taint[v.ArgID(ai)] {
					return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s to //go:uintptrescapes %s",
						fn.Sym(), vid, v.ArgID(ai), calleeSym)
				}
			}
			return nil
		}
		es := lookupFuncFacts(pkg, facts, specFacts, calleeSym).Escape()
		if ov != nil {
			es = ov.lookupEscape(calleeSym)
		}
		noEsc := isNoEscapeCall(callee, v)
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if st.hasROBytes && st.roBytesTaint[arg] && !es.ParamReadOnly(ai) {
				return fmt.Errorf("escape verify: %s %s passes zero-copy read-only []byte(s) %s to non-readonly param %d of %s",
					fn.Sym(), vid, arg, ai, calleeSym)
			}
			if !noEsc && st.taint[arg] && es.ParamEscapes(ai) {
				return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s to escaping param %d of %s",
					fn.Sym(), vid, arg, ai, calleeSym)
			}
		}

	case goir.OpIfaceCall:
		es := facts.IfaceSlotForPkg(pkg.PkgPath(), goir.IfaceCallSlotKey(v)).Escape()
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if st.hasROBytes && st.roBytesTaint[arg] && !es.ParamReadOnly(ai) {
				return fmt.Errorf("escape verify: %s %s passes zero-copy read-only []byte(s) %s to non-readonly iface param %d",
					fn.Sym(), vid, arg, ai)
			}
			if st.taint[arg] && es.ParamEscapes(ai) {
				return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s to escaping iface param %d",
					fn.Sym(), vid, arg, ai)
			}
		}

	case goir.OpCallIndirect:
		if v.NumArgs() >= 1 {
			if cSym, _, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
				callee := pkg.Func(cSym)
				if !callee.Valid() || !callee.HasUintptrEscapes() {
					es := lookupFuncFacts(pkg, facts, specFacts, cSym).Escape()
					if ov != nil {
						es = ov.lookupEscape(cSym)
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						arg := v.ArgID(ai)
						if st.hasROBytes && st.roBytesTaint[arg] && !es.ParamReadOnly(ai-1) {
							return fmt.Errorf("escape verify: %s %s passes zero-copy read-only []byte(s) %s to non-readonly indirect param %d",
								fn.Sym(), vid, arg, ai-1)
						}
						if st.taint[arg] && es.ParamEscapes(ai-1) {
							return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s to escaping indirect param %d of %s",
								fn.Sym(), vid, arg, ai-1, cSym)
						}
					}
					return nil
				}
			}
		}
		for ai := 1; ai < v.NumArgs(); ai++ {
			if st.taint[v.ArgID(ai)] {
				return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s to indirect call arg %d",
					fn.Sym(), vid, v.ArgID(ai), ai)
			}
		}

	case goir.OpForeignCall:
		if !v.HasFlag(goir.FlagNoEscape) {
			for ai := range v.NumArgs() {
				if st.taint[v.ArgID(ai)] {
					return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s to escaping OpForeignCall %s",
						fn.Sym(), vid, v.ArgID(ai), v.SymName())
				}
			}
		}
		if st.hasROBytes {
			for ai := range v.NumArgs() {
				if st.roBytesTaint[v.ArgID(ai)] {
					return fmt.Errorf("escape verify: %s %s passes zero-copy read-only []byte(s) %s to OpForeignCall %s",
						fn.Sym(), vid, v.ArgID(ai), v.SymName())
				}
			}
		}
	}
	return nil
}

func verifyFuncReadOnlyMask(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	roMask uint64,
	rootsCache *storeRootsCache,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) error {
	if fn.Sym() == "internal/abi.NoEscape" {
		return nil
	}
	if fn.HasUintptrEscapes() {
		return fmt.Errorf("escape verify: //go:uintptrescapes %s claims non-zero ReadOnlyParamMask 0x%x on pointer params",
			fn.Sym(), roMask)
	}
	if rootsCache == nil {
		rootsCache = newStoreRootsCache(fn)
	}
	nVals := fn.NumValues()
	directRO := make([]uint64, nVals)
	derefRO := make([]uint64, nVals)
	rootStoredRO := make(map[ssa.ValueID]uint64)
	callProjs := make(map[ssa.ValueID][]slotProj)

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpParam {
				idx := int(v.AuxInt())
				if idx >= 0 && idx < 64 && roMask&(uint64(1)<<uint(idx)) != 0 && v.Type().HasPointers() {
					directRO[vid] = uint64(1) << uint(idx)
				}
			} else if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() {
				src := v.ArgID(0)
				callProjs[src] = append(callProjs[src], slotProj{slot: int(v.AuxInt()), vid: vid})
			}
		}
	}

	var lazyUsers [][]ssa.ValueID
	ensureUsers := func() [][]ssa.ValueID {
		if lazyUsers == nil {
			lazyUsers = goir.BuildValueUsers(fn)
		}
		return lazyUsers
	}

	for {
		changed := false
		orDirect := func(id ssa.ValueID, m uint64) {
			if id != ssa.NoValue && m != 0 && (directRO[id]|m) != directRO[id] {
				directRO[id] |= m
				changed = true
			}
		}
		orDeref := func(id ssa.ValueID, m uint64) {
			if id != ssa.NoValue && m != 0 && (derefRO[id]|m) != derefRO[id] {
				derefRO[id] |= m
				changed = true
			}
		}
		orRoot := func(r ssa.ValueID, m uint64) {
			if r != ssa.NoValue && m != 0 && (rootStoredRO[r]|m) != rootStoredRO[r] {
				rootStoredRO[r] |= m
				changed = true
			}
		}

		for _, bid := range rpo {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				v := fn.Value(vid)
				switch v.Op() {
				case goir.OpSelectN:
					if v.IsMemory() || v.NumArgs() != 1 {
						continue
					}
					src := v.Arg(0)
					switch src.Op() {
					case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect,
						goir.OpForeignCall, goir.OpChanRecv:
					case goir.OpLoad, goir.OpMapLookup, goir.OpMapIterNext, goir.OpAtomic:
						if v.Type().HasPointers() && src.NumArgs() > 0 {
							ptr := src.ArgID(0)
							orDeref(vid, directRO[ptr]|derefRO[ptr])
							if len(rootStoredRO) > 0 {
								roots, _ := rootsCache.get(ptr)
								for _, r := range roots {
									orDeref(vid, rootStoredRO[r])
								}
							}
						}
					case goir.OpMakeTuple:
						if idx := int(v.AuxInt()); idx >= 0 && idx < src.NumArgs() &&
							(v.Type().HasPointers() || v.Type().Kind() == goir.TypeUintptr) {
							orDirect(vid, directRO[src.ArgID(idx)])
							orDeref(vid, derefRO[src.ArgID(idx)])
						}
					default:
						if v.Type().HasPointers() {
							orDirect(vid, directRO[src.ID()])
							orDeref(vid, derefRO[src.ID()])
						}
					}

				case goir.OpLoad, goir.OpMapLookup:
					if !v.Type().IsTuple() && !v.IsMemory() && v.Type().HasPointers() && v.NumArgs() > 0 {
						ptr := v.ArgID(0)
						orDeref(vid, directRO[ptr]|derefRO[ptr])
						if len(rootStoredRO) > 0 {
							roots, _ := rootsCache.get(ptr)
							for _, r := range roots {
								orDeref(vid, rootStoredRO[r])
							}
						}
					}

				case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
					goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
					goir.OpIfaceData, goir.OpTypeAssert:
					if v.NumArgs() > 0 {
						orDirect(vid, directRO[v.ArgID(0)])
						orDeref(vid, derefRO[v.ArgID(0)])
					}

				case goir.OpConvert:
					if v.NumArgs() > 0 {
						src := v.Arg(0)
						dstT := resultDataType(v)
						if dstT.Valid() && dstT.Kind() == goir.TypeUintptr {
							if src.Type().HasPointers() && (directRO[src.ID()]|derefRO[src.ID()]) != 0 {
								u := ensureUsers()
								if recons, ok := goir.IsPointerArithUintptr(fn, vid, u); ok {
									for _, rid := range recons {
										orDirect(rid, directRO[src.ID()])
										orDeref(rid, derefRO[src.ID()])
									}
								} else if !goir.IsPureAddressCompareUintptr(fn, vid, u) {
									orDirect(vid, directRO[src.ID()])
									orDeref(vid, derefRO[src.ID()])
								}
							}
						} else if !isStringToBytes(v) && !isBytesToString(v) &&
							(src.Type().HasPointers() || src.Type().Kind() == goir.TypeUintptr) &&
							(!dstT.Valid() || dstT.HasPointers()) {
							orDirect(vid, directRO[src.ID()])
							orDeref(vid, derefRO[src.ID()])
						}
					}

				case goir.OpPhi:
					if !v.IsMemory() && (v.Type().HasPointers() || v.Type().Kind() == goir.TypeUintptr) {
						for ai := range v.NumArgs() {
							orDirect(vid, directRO[v.ArgID(ai)])
							orDeref(vid, derefRO[v.ArgID(ai)])
						}
					}

				case goir.OpMakeTuple, goir.OpMakeIface:
					if !v.IsMemory() {
						for ai := range v.NumArgs() {
							orDirect(vid, directRO[v.ArgID(ai)])
							orDeref(vid, derefRO[v.ArgID(ai)])
						}
					}

				case goir.OpSliceMake:
					if v.NumArgs() >= 2 {
						k := v.Arg(0).Type().Kind()
						if k == goir.TypePointer || k == goir.TypeUnsafePtr {
							orDirect(vid, directRO[v.ArgID(0)])
							orDeref(vid, derefRO[v.ArgID(0)])
						}
					}

				case goir.OpIntrinsic:
					if (v.SymName() == "unsafe.Slice" || v.SymName() == "unsafe.String") && v.NumArgs() > 0 {
						orDirect(vid, directRO[v.ArgID(0)])
						orDeref(vid, derefRO[v.ArgID(0)])
					}

				case goir.OpStore:
					if v.NumArgs() >= 2 {
						if vm := directRO[v.ArgID(1)] | derefRO[v.ArgID(1)]; vm != 0 {
							roots, _ := rootsCache.get(v.ArgID(0))
							for _, r := range roots {
								orRoot(r, vm)
							}
						}
					}

				case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect:
					if v.Op() == goir.OpCall && (facts.IsPrunedReflectCall(pkg.PkgPath(), v.SymName()) ||
						facts.IsPrunedInitHelperCall(pkg.PkgPath(), v.SymName())) {
						continue
					}
					if v.Op() == goir.OpCall && v.SymName() == "internal/abi.NoEscape" && v.NumArgs() == 1 {
						arg := v.ArgID(0)
						for _, p := range callProjs[vid] {
							orDirect(p.vid, directRO[arg])
							orDeref(p.vid, derefRO[arg])
						}
						continue
					}
					es, argOff := verifyCallSummary(pkg, fn, v, facts, specFacts, nil)
					for ai := argOff; ai < v.NumArgs(); ai++ {
						arg := v.ArgID(ai)
						dm, drm := directRO[arg], derefRO[arg]
						if dm == 0 && drm == 0 {
							continue
						}
						paramIdx := ai - argOff
						if es.ParamAliasesReturn(paramIdx) {
							for _, p := range callProjs[vid] {
								if !es.HasExactReturnSlots(paramIdx) || es.ParamAliasesReturnSlot(paramIdx, p.slot) {
									orDirect(p.vid, dm)
									orDeref(p.vid, drm)
								}
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}

	firstParamIdx := func(mask uint64) int {
		for k := range 64 {
			if mask&(uint64(1)<<uint(k)) != 0 {
				return k
			}
		}
		return -1
	}
	mutMaskOf := func(id ssa.ValueID) uint64 { return directRO[id] | derefRO[id] }
	callMutMaskOf := func(id ssa.ValueID) uint64 {
		m := directRO[id] | derefRO[id]
		if len(rootStoredRO) == 0 {
			return m
		}
		roots, _ := rootsCache.get(id)
		for _, r := range roots {
			m |= rootStoredRO[r]
		}
		return m
	}

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpStore:
				if v.NumArgs() >= 2 {
					if m := mutMaskOf(v.ArgID(0)); m != 0 {
						return fmt.Errorf("escape verify: %s %s mutates ReadOnlyParamMask param %d via OpStore",
							fn.Sym(), vid, firstParamIdx(m))
					}
					if m := callMutMaskOf(v.ArgID(1)); m != 0 {
						if _, sinkEsc := rootsCache.get(v.ArgID(0)); sinkEsc {
							return fmt.Errorf("escape verify: %s %s stores ReadOnlyParamMask param %d into escaping memory",
								fn.Sym(), vid, firstParamIdx(m))
						}
					}
				}
			case goir.OpMemCopy, goir.OpSliceCopy:
				if v.NumArgs() >= 1 {
					if m := mutMaskOf(v.ArgID(0)); m != 0 {
						return fmt.Errorf("escape verify: %s %s mutates ReadOnlyParamMask param %d via %s",
							fn.Sym(), vid, firstParamIdx(m), v.Op())
					}
				}
			case goir.OpMemZero, goir.OpMapClear, goir.OpMapDelete, goir.OpSliceAppend,
				goir.OpChanClose, goir.OpChanRecv:
				if v.NumArgs() >= 1 {
					if m := mutMaskOf(v.ArgID(0)); m != 0 {
						return fmt.Errorf("escape verify: %s %s mutates ReadOnlyParamMask param %d via %s",
							fn.Sym(), vid, firstParamIdx(m), v.Op())
					}
				}
			case goir.OpMapAssign:
				if v.NumArgs() >= 1 {
					if m := mutMaskOf(v.ArgID(0)); m != 0 {
						return fmt.Errorf("escape verify: %s %s mutates ReadOnlyParamMask param %d via OpMapAssign",
							fn.Sym(), vid, firstParamIdx(m))
					}
				}
			case goir.OpAtomic:
				if v.NumArgs() >= 1 {
					if m := mutMaskOf(v.ArgID(0)); m != 0 {
						return fmt.Errorf("escape verify: %s %s performs OpAtomic on ReadOnlyParamMask param %d",
							fn.Sym(), vid, firstParamIdx(m))
					}
				}
			case goir.OpCall:
				calleeSym := v.SymName()
				if calleeSym == "internal/abi.NoEscape" ||
					facts.IsPrunedReflectCall(pkg.PkgPath(), calleeSym) ||
					facts.IsPrunedInitHelperCall(pkg.PkgPath(), calleeSym) {
					continue
				}
				es := lookupFuncFacts(pkg, facts, specFacts, calleeSym).Escape()
				for ai := range v.NumArgs() {
					if m := callMutMaskOf(v.ArgID(ai)); m != 0 && !es.ParamReadOnly(ai) {
						return fmt.Errorf("escape verify: %s %s passes ReadOnlyParamMask param %d to non-readonly param %d of %s",
							fn.Sym(), vid, firstParamIdx(m), ai, calleeSym)
					}
				}
			case goir.OpIfaceCall:
				es := facts.IfaceSlotForPkg(pkg.PkgPath(), goir.IfaceCallSlotKey(v)).Escape()
				for ai := range v.NumArgs() {
					if m := callMutMaskOf(v.ArgID(ai)); m != 0 && !es.ParamReadOnly(ai) {
						return fmt.Errorf("escape verify: %s %s passes ReadOnlyParamMask param %d to non-readonly iface param %d",
							fn.Sym(), vid, firstParamIdx(m), ai)
					}
				}
			case goir.OpCallIndirect:
				if v.NumArgs() >= 1 {
					if cSym, _, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
						es := lookupFuncFacts(pkg, facts, specFacts, cSym).Escape()
						for ai := 1; ai < v.NumArgs(); ai++ {
							if m := callMutMaskOf(v.ArgID(ai)); m != 0 && !es.ParamReadOnly(ai-1) {
								return fmt.Errorf("escape verify: %s %s passes ReadOnlyParamMask param %d to non-readonly indirect param %d of %s",
									fn.Sym(), vid, firstParamIdx(m), ai-1, cSym)
							}
						}
						continue
					}
				}
				for ai := 1; ai < v.NumArgs(); ai++ {
					if m := callMutMaskOf(v.ArgID(ai)); m != 0 {
						return fmt.Errorf("escape verify: %s %s passes ReadOnlyParamMask param %d to indirect call arg %d",
							fn.Sym(), vid, firstParamIdx(m), ai)
					}
				}
			case goir.OpForeignCall, goir.OpGoSpawn, goir.OpChanSend, goir.OpChanSelect, goir.OpLLVMIntrinsic:
				for ai := range v.NumArgs() {
					if m := callMutMaskOf(v.ArgID(ai)); m != 0 {
						return fmt.Errorf("escape verify: %s %s passes ReadOnlyParamMask param %d to mutating %s",
							fn.Sym(), vid, firstParamIdx(m), v.Op())
					}
				}
			}
		}
	}
	return nil
}

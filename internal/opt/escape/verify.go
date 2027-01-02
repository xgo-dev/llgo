package escape

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// VerifySoundness validates post-optimization escape, stack/dstack placement,
// FlagNoScan, FlagDStackSlot, zero-copy conversion, and ReadOnlyParamMask
// invariants across all defined functions in pkg. It is read-only, fail-closed,
// and designed to run in sub-millisecond time in tests and verify mode.
func VerifySoundness(pkg *goir.Package, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) error {
	if pkg == nil {
		return fmt.Errorf("escape verify: nil package")
	}
	ov := refinePkgEscape(pkg, facts, specFacts)
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if err := verifyFuncSoundnessWithOverlay(pkg, fn, facts, specFacts, ov); err != nil {
			return err
		}
	}
	return nil
}

// VerifyFuncSoundness validates escape/stack-alloc/dstack and ReadOnlyParamMask
// invariants for a single defined GoIR function.
func VerifyFuncSoundness(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) error {
	if pkg == nil || !fn.Valid() || !fn.IsDefined() {
		return nil
	}
	ov := refinePkgEscape(pkg, facts, specFacts)
	return verifyFuncSoundnessWithOverlay(pkg, fn, facts, specFacts, ov)
}

func verifyFuncSoundnessWithOverlay(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts, ov *pkgEscapeOverlay) error {
	needAllocCheck := fn.HasFeature(goir.FeatHasAllocSite)
	roMask := uint64(0)
	if facts != nil || specFacts != nil {
		ff := lookupFuncFacts(pkg, facts, specFacts, fn.Sym())
		if es := ff.Escape(); es.Known() {
			sig := fn.Sig()
			nParams := min(sig.NumParams(), 64)
			for i := range nParams {
				if sig.Param(i).HasPointers() && es.ParamReadOnly(i) {
					roMask |= uint64(1) << uint(i)
				}
			}
		}
	}
	if !needAllocCheck && roMask == 0 {
		return nil
	}
	rpo := goir.ConstReachableRPO(fn, fn.DomTree().RPO())
	if len(rpo) == 0 {
		return nil
	}
	rootsCache := newStoreRootsCache(fn)
	if needAllocCheck {
		if err := verifyFuncAllocEscape(pkg, fn, rpo, rootsCache, facts, specFacts, ov); err != nil {
			return err
		}
	}
	if roMask != 0 {
		if err := verifyFuncReadOnlyMask(pkg, fn, rpo, roMask, rootsCache, facts, specFacts); err != nil {
			return err
		}
	}
	return nil
}

// VerifyFuncReadOnlyParamMask validates that fn obeys the given ReadOnlyParamMask
// (bit k set => fn must never mutate memory reachable through pointer param k).
func VerifyFuncReadOnlyParamMask(
	pkg *goir.Package,
	fn goir.Func,
	roMask uint64,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) error {
	if pkg == nil || !fn.Valid() || !fn.IsDefined() || roMask == 0 {
		return nil
	}
	rpo := goir.ConstReachableRPO(fn, fn.DomTree().RPO())
	if len(rpo) == 0 {
		return nil
	}
	return verifyFuncReadOnlyMask(pkg, fn, rpo, roMask, newStoreRootsCache(fn), facts, specFacts)
}

type allocVerifyState struct {
	isNonEscRoot      []bool
	taint             []bool
	roBytesTaint      []bool
	rootHoldsTaint    []bool
	rootHoldsExtTaint []bool
	hasAnyRootTaint   bool
	hasROBytes        bool
	rootsCache        *storeRootsCache
	callProjs         map[ssa.ValueID][]slotProj
	lazyUsers         [][]ssa.ValueID
}

func (st *allocVerifyState) users(fn goir.Func) [][]ssa.ValueID {
	if st.lazyUsers == nil {
		st.lazyUsers = goir.BuildValueUsers(fn)
	}
	return st.lazyUsers
}

func verifyFuncAllocEscape(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	rootsCache *storeRootsCache,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	ov *pkgEscapeOverlay,
) error {
	nVals := fn.NumValues()
	st := &allocVerifyState{
		isNonEscRoot:      make([]bool, nVals),
		taint:             make([]bool, nVals),
		roBytesTaint:      make([]bool, nVals),
		rootHoldsTaint:    make([]bool, nVals),
		rootHoldsExtTaint: make([]bool, nVals),
		rootsCache:        rootsCache,
		callProjs:         make(map[ssa.ValueID][]slotProj),
	}

	hasAnyRoot := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if err := verifyNoScanFlag(pkg, fn, v); err != nil {
				return err
			}
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() {
				src := v.ArgID(0)
				st.callProjs[src] = append(st.callProjs[src], slotProj{slot: int(v.AuxInt()), vid: vid})
			}
			if isNonEscapingAllocRoot(v) {
				st.isNonEscRoot[vid] = true
				st.taint[vid] = true
				hasAnyRoot = true
				if isStringToBytes(v) && v.HasFlag(goir.FlagDStack) {
					st.roBytesTaint[vid] = true
					st.hasROBytes = true
				}
			}
			if slotID, ok := dstackSlotPtrArg(v); ok {
				st.isNonEscRoot[vid] = true
				st.taint[vid] = true
				st.taint[slotID] = true
				hasAnyRoot = true
			}
		}
	}
	if !hasAnyRoot {
		return nil
	}

	propagateAllocTaint(pkg, fn, rpo, st, facts, specFacts, ov)
	return checkAllocSinks(pkg, fn, rpo, st, facts, specFacts, ov)
}

func propagateAllocTaint(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	st *allocVerifyState,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	ov *pkgEscapeOverlay,
) {
	for {
		changed := false
		markTaint := func(id ssa.ValueID, v bool) {
			if id != ssa.NoValue && v && !st.taint[id] {
				st.taint[id] = true
				changed = true
			}
		}
		markRO := func(id ssa.ValueID, v bool) {
			if id != ssa.NoValue && v && !st.roBytesTaint[id] {
				st.roBytesTaint[id] = true
				changed = true
			}
		}
		markRootHolds := func(r ssa.ValueID) {
			if r != ssa.NoValue && !st.rootHoldsTaint[r] {
				st.rootHoldsTaint[r] = true
				st.hasAnyRootTaint = true
				changed = true
			}
		}
		markRootHoldsExt := func(r ssa.ValueID) {
			if r != ssa.NoValue && !st.rootHoldsExtTaint[r] {
				st.rootHoldsExtTaint[r] = true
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
						if st.hasAnyRootTaint && v.Type().HasPointers() && src.NumArgs() > 0 {
							roots, _ := st.rootsCache.get(src.ArgID(0))
							for _, r := range roots {
								if st.rootHoldsTaint[r] {
									markTaint(vid, true)
								}
							}
						}
					case goir.OpMakeTuple:
						if idx := int(v.AuxInt()); idx >= 0 && idx < src.NumArgs() &&
							(v.Type().HasPointers() || v.Type().Kind() == goir.TypeUintptr) {
							markTaint(vid, st.taint[src.ArgID(idx)])
							markRO(vid, st.roBytesTaint[src.ArgID(idx)])
						}
					default:
						if v.Type().HasPointers() {
							markTaint(vid, st.taint[src.ID()])
							markRO(vid, st.roBytesTaint[src.ID()])
						}
					}

				case goir.OpLoad, goir.OpMapLookup:
					if st.hasAnyRootTaint && !v.Type().IsTuple() && !v.IsMemory() && v.Type().HasPointers() && v.NumArgs() > 0 {
						roots, _ := st.rootsCache.get(v.ArgID(0))
						for _, r := range roots {
							if st.rootHoldsTaint[r] {
								markTaint(vid, true)
							}
						}
					}

				case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
					goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
					goir.OpIfaceData, goir.OpTypeAssert:
					if v.NumArgs() > 0 {
						markTaint(vid, st.taint[v.ArgID(0)])
						markRO(vid, st.roBytesTaint[v.ArgID(0)])
					}

				case goir.OpConvert:
					if v.NumArgs() > 0 {
						src := v.Arg(0)
						dstT := resultDataType(v)
						if dstT.Valid() && dstT.Kind() == goir.TypeUintptr {
							if src.Type().HasPointers() && st.taint[src.ID()] {
								if recons, ok := goir.IsPointerArithUintptr(fn, vid, st.users(fn)); ok {
									for _, rid := range recons {
										markTaint(rid, true)
									}
								}
							}
						} else if !isStringToBytes(v) && !isBytesToString(v) &&
							(src.Type().HasPointers() || src.Type().Kind() == goir.TypeUintptr) &&
							(!dstT.Valid() || dstT.HasPointers()) {
							markTaint(vid, st.taint[src.ID()])
							markRO(vid, st.roBytesTaint[src.ID()])
						}
					}

				case goir.OpPhi:
					if !v.IsMemory() && (v.Type().HasPointers() || v.Type().Kind() == goir.TypeUintptr) {
						for ai := range v.NumArgs() {
							markTaint(vid, st.taint[v.ArgID(ai)])
							markRO(vid, st.roBytesTaint[v.ArgID(ai)])
						}
					}

				case goir.OpMakeTuple:
					if !v.IsMemory() {
						for ai := range v.NumArgs() {
							markTaint(vid, st.taint[v.ArgID(ai)])
							markRO(vid, st.roBytesTaint[v.ArgID(ai)])
						}
					}

				case goir.OpMakeIface:
					if v.NumArgs() > 0 {
						markTaint(vid, st.taint[v.ArgID(0)])
					}

				case goir.OpMakeClosure:
					for ai := range v.NumArgs() {
						if st.taint[v.ArgID(ai)] {
							markTaint(vid, true)
							markRootHolds(vid)
						}
					}

				case goir.OpSliceMake:
					if v.NumArgs() >= 2 {
						k := v.Arg(0).Type().Kind()
						if k == goir.TypePointer || k == goir.TypeUnsafePtr {
							markTaint(vid, st.taint[v.ArgID(0)])
							markRO(vid, st.roBytesTaint[v.ArgID(0)])
						}
					}

				case goir.OpSliceAppend:
					if v.NumArgs() > 0 {
						markTaint(vid, st.taint[v.ArgID(0)])
						dstT := v.Arg(0).Type()
						elemHasPtrs := dstT.Kind() != goir.TypeSlice || dstT.Elem().HasPointers()
						if elemHasPtrs {
							if v.AuxInt() != 0 && v.NumArgs() >= 2 {
								if st.hasAnyRootTaint {
									srcRoots, _ := st.rootsCache.get(v.ArgID(1))
									for _, sr := range srcRoots {
										if st.rootHoldsTaint[sr] {
											markRootHolds(vid)
											dstRoots, _ := st.rootsCache.get(v.ArgID(0))
											for _, dr := range dstRoots {
												markRootHolds(dr)
											}
											break
										}
									}
								}
							} else {
								for ai := 1; ai < v.NumArgs(); ai++ {
									if st.taint[v.ArgID(ai)] {
										markRootHolds(vid)
										roots, _ := st.rootsCache.get(v.ArgID(0))
										for _, r := range roots {
											markRootHolds(r)
										}
									}
								}
							}
						}
					}

				case goir.OpIntrinsic:
					if (v.SymName() == "unsafe.Slice" || v.SymName() == "unsafe.String") && v.NumArgs() > 0 {
						markTaint(vid, st.taint[v.ArgID(0)])
						markRO(vid, st.roBytesTaint[v.ArgID(0)])
					}

				case goir.OpStore:
					if v.NumArgs() >= 2 && st.taint[v.ArgID(1)] {
						dstRoots, _ := st.rootsCache.get(v.ArgID(0))
						valRoots, valSink := st.rootsCache.get(v.ArgID(1))
						for _, r := range dstRoots {
							markRootHolds(r)
							if valSink || len(valRoots) == 0 {
								markRootHoldsExt(r)
								continue
							}
							for _, vr := range valRoots {
								if vr != r {
									markRootHoldsExt(r)
									break
								}
							}
						}
					}

				case goir.OpMemCopy, goir.OpSliceCopy:
					if st.hasAnyRootTaint && v.NumArgs() >= 2 && copyMayTransferPointers(v) {
						srcRoots, _ := st.rootsCache.get(v.ArgID(1))
						for _, sr := range srcRoots {
							if st.rootHoldsTaint[sr] {
								dstRoots, _ := st.rootsCache.get(v.ArgID(0))
								for _, dr := range dstRoots {
									markRootHolds(dr)
									if sr != dr || st.rootHoldsExtTaint[sr] {
										markRootHoldsExt(dr)
									}
								}
								break
							}
						}
					}

				case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect:
					if v.Op() == goir.OpCall {
						if v.SymName() == "internal/abi.NoEscape" ||
							facts.IsPrunedReflectCall(pkg.PkgPath(), v.SymName()) ||
							facts.IsPrunedInitHelperCall(pkg.PkgPath(), v.SymName()) {
							continue
						}
						if isNoEscapeCall(pkg.Func(v.SymName()), v) {
							continue
						}
					}
					es, argOff := verifyCallSummary(pkg, fn, v, facts, specFacts, ov)
					for ai := argOff; ai < v.NumArgs(); ai++ {
						arg := v.ArgID(ai)
						if !st.taint[arg] && !st.roBytesTaint[arg] {
							continue
						}
						paramIdx := ai - argOff
						if es.ParamAliasesReturn(paramIdx) {
							for _, p := range st.callProjs[vid] {
								if !es.HasExactReturnSlots(paramIdx) || es.ParamAliasesReturnSlot(paramIdx, p.slot) {
									markTaint(p.vid, st.taint[arg])
									markRO(p.vid, st.roBytesTaint[arg])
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
}

func checkAllocSinks(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	st *allocVerifyState,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	ov *pkgEscapeOverlay,
) error {
	staticDeferNoSusp := facts != nil &&
		!lookupFuncFacts(pkg, facts, specFacts, fn.Sym()).MaySuspend() &&
		canUseStaticDeferEscape(fn, rpo)

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpStore:
				if v.NumArgs() >= 2 {
					dst, val := v.ArgID(0), v.ArgID(1)
					if st.hasROBytes && st.roBytesTaint[dst] {
						return fmt.Errorf("escape verify: %s %s mutates zero-copy read-only []byte(s) via OpStore", fn.Sym(), vid)
					}
					if st.taint[val] {
						if err := verifyLocalStoreTarget(fn, vid, dst, val, st.isNonEscRoot, st.rootsCache); err != nil {
							return err
						}
					}
				}

			case goir.OpMemCopy, goir.OpSliceCopy:
				if v.NumArgs() >= 2 {
					dst, src := v.ArgID(0), v.ArgID(1)
					if st.hasROBytes && st.roBytesTaint[dst] {
						return fmt.Errorf("escape verify: %s %s mutates zero-copy read-only []byte(s) via %s", fn.Sym(), vid, v.Op())
					}
					if st.hasAnyRootTaint && copyMayTransferPointers(v) {
						srcRoots, _ := st.rootsCache.get(src)
						for _, sr := range srcRoots {
							if st.rootHoldsTaint[sr] {
								if err := verifyLocalStoreTarget(fn, vid, dst, src, st.isNonEscRoot, st.rootsCache); err != nil {
									return err
								}
								break
							}
						}
					}
				}

			case goir.OpMemZero, goir.OpSliceAppend:
				if st.hasROBytes && v.NumArgs() >= 1 && st.roBytesTaint[v.ArgID(0)] {
					return fmt.Errorf("escape verify: %s %s mutates zero-copy read-only []byte(s) via %s", fn.Sym(), vid, v.Op())
				}

			case goir.OpMapAssign:
				if v.NumArgs() >= 3 && (st.taint[v.ArgID(1)] || st.taint[v.ArgID(2)]) {
					if err := verifyLocalStoreTarget(fn, vid, v.ArgID(0), v.ArgID(2), st.isNonEscRoot, st.rootsCache); err != nil {
						return err
					}
				}

			case goir.OpChanSend:
				if v.NumArgs() >= 2 && st.taint[v.ArgID(1)] {
					return fmt.Errorf("escape verify: %s %s sends non-escaping stack/dstack pointer %s on channel",
						fn.Sym(), vid, v.ArgID(1))
				}

			case goir.OpChanSelect:
				// OpChanSelect (both non-blocking and blocking) reads its cas0
				// descriptor synchronously before suspending and never retains
				// cas0 past runtime.selectgo. The local cas0 root may remain
				// non-escaping (stack or FlagCrossSuspend Per-G LIFO dstack)
				// and hold self-interior pointers (e.g. &cas0.valSlot), while
				// any external non-escaping pointer stored into cas0 (such as
				// a send payload) or a zero-copy read-only []byte(s) is unsound.
				for ai := range v.NumArgs() {
					arg := v.ArgID(ai)
					if st.hasROBytes && st.roBytesTaint[arg] {
						return fmt.Errorf("escape verify: %s %s mutates zero-copy read-only []byte(s) via OpChanSelect",
							fn.Sym(), vid)
					}
					if !st.taint[arg] {
						continue
					}
					roots, sinkEsc := st.rootsCache.get(arg)
					if sinkEsc {
						return fmt.Errorf("escape verify: %s %s passes non-escaping pointer %s with unresolved root to OpChanSelect",
							fn.Sym(), vid, arg)
					}
					for _, r := range roots {
						if st.rootHoldsExtTaint[r] {
							return fmt.Errorf("escape verify: %s %s passes OpChanSelect descriptor %s (root %s) holding external non-escaping payload",
								fn.Sym(), vid, arg, r)
						}
					}
				}

			case goir.OpGoSpawn, goir.OpPanic:
				for ai := range v.NumArgs() {
					if st.taint[v.ArgID(ai)] {
						return fmt.Errorf("escape verify: %s %s escapes non-escaping pointer %s via %s",
							fn.Sym(), vid, v.ArgID(ai), v.Op())
					}
				}

			case goir.OpDeferPush:
				if err := verifyDeferPushSink(pkg, fn, v, st, staticDeferNoSusp, facts, specFacts); err != nil {
					return err
				}

			case goir.OpAtomic:
				if st.hasROBytes && v.NumArgs() >= 1 && st.roBytesTaint[v.ArgID(0)] {
					return fmt.Errorf("escape verify: %s %s mutates zero-copy read-only []byte(s) via OpAtomic", fn.Sym(), vid)
				}
				for ai := 1; ai < v.NumArgs(); ai++ {
					if v.Arg(ai).Type().HasPointers() && st.taint[v.ArgID(ai)] {
						if err := verifyLocalStoreTarget(fn, vid, v.ArgID(0), v.ArgID(ai), st.isNonEscRoot, st.rootsCache); err != nil {
							return err
						}
					}
				}

			case goir.OpConvert:
				if v.NumArgs() > 0 && st.taint[v.ArgID(0)] {
					src := v.Arg(0)
					dstT := resultDataType(v)
					if dstT.Valid() && dstT.Kind() == goir.TypeUintptr && src.Type().HasPointers() {
						u := st.users(fn)
						if !goir.IsPureAddressCompareUintptr(fn, vid, u) &&
							!goir.IsNoEscapeCallOnlyUintptr(pkg, fn, vid, u) {
							if _, ok := goir.IsPointerArithUintptr(fn, vid, u); !ok {
								return fmt.Errorf("escape verify: %s %s converts non-escaping pointer %s to escaping uintptr",
									fn.Sym(), vid, src.ID())
							}
						}
					}
				}

			case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect, goir.OpForeignCall:
				if err := verifyCallEscapeSink(pkg, fn, v, st, facts, specFacts, ov); err != nil {
					return err
				}
			}
		}

		if b.Kind() == goir.BlockRet || b.Kind() == goir.BlockExit {
			for ci := range b.NumControls() {
				if ctrl := b.Control(ci); st.taint[ctrl] {
					return fmt.Errorf("escape verify: %s %s escapes non-escaping stack/dstack pointer %s via %s",
						fn.Sym(), bid, ctrl, b.Kind())
				}
			}
		}
	}
	return nil
}

func copyMayTransferPointers(v goir.Value) bool {
	if v.NumArgs() < 2 {
		return true
	}
	checkType := func(t goir.Type) (known bool, hasPtr bool) {
		if !t.Valid() {
			return false, true
		}
		switch t.Kind() {
		case goir.TypeSlice, goir.TypePointer:
			if elem := t.Elem(); elem.Valid() {
				return true, elem.HasPointers()
			}
		case goir.TypeString:
			return true, false
		}
		return false, true
	}
	if ok, hp := checkType(v.Arg(0).Type()); ok && !hp {
		return false
	}
	if ok, hp := checkType(v.Arg(1).Type()); ok && !hp {
		return false
	}
	return true
}

// Package prove implements Stage 4.4 bounds-check and nil-check elimination
// over a mutable working GoIR package using dominator-tree scoped interval
// bounds, an endpoint-indexed relational inequality graph, and natural-loop
// induction-variable analysis (mirroring cmd/compile/internal/ssa/prove.go
// and loopbce.go).
package prove

import (
	"fmt"
	"io"
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Options configures -d=prove diagnostics and per-worker scratch cache reuse.
type Options struct {
	Cache      *ssa.Cache
	Debug      int       // -d=prove diagnostic verbosity (0=off)
	DiagWriter io.Writer // Optional destination for -d=prove diagnostics
}

// Run proves in-bounds and non-nil facts using dominator trees, scoped
// branch/relational facts, and natural loop induction variables inside the
// mutable working package pkg (cloning only modified functions via
// fn.CloneInto(pkg) + pkg.ReplaceFunc). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("prove: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("prove: expected mutable working package from opt.Run")
	}

	var externWeakGlobals map[string]bool
	for gi := range pkg.NumGlobals() {
		if g := pkg.Global(gi); g.External && g.Weak {
			if externWeakGlobals == nil {
				externWeakGlobals = make(map[string]bool)
			}
			externWeakGlobals[g.Sym] = true
		}
	}

	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		if err := proveFunc(pkg, fn, externWeakGlobals, opts); err != nil {
			return err
		}
	}
	return nil
}

func proveFunc(pkg *goir.Package, fn goir.Func, externWeakGlobals map[string]bool, opts Options) error {
	// O(1) feature fast-skip: functions without checks, memory/index ops, or
	// nil-checked indirect/interface calls skip DomTree/Loops zero-clone.
	if !fn.HasFeature(goir.FeatHasCheckOrMem | goir.FeatHasIfaceCall | goir.FeatHasIndirectCall) {
		return nil
	}

	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil
	}

	// Confirm at least one reachable block has an interesting op before Loops.
	interesting := false
	hasCheckOrIndex := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch fn.Value(b.ValueID(vi)).Op() {
			case goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
				goir.OpIndexAddr, goir.OpStringIndex:
				interesting = true
				hasCheckOrIndex = true
			case goir.OpLoad, goir.OpStore, goir.OpIfaceCall, goir.OpCallIndirect:
				interesting = true
			}
			if hasCheckOrIndex {
				break
			}
		}
		if hasCheckOrIndex {
			break
		}
	}
	if !interesting {
		return nil
	}

	if hasCheckOrIndex {
		if threaded, nextDT, ok := threadShortCircuitBoolPhis(pkg, fn, dt); ok {
			fn = threaded
			dt = nextDT
			rpo = dt.RPO()
			if len(rpo) == 0 {
				return nil
			}
		}
	}

	loops := fn.Loops()
	ivFacts := findLoopIndVars(fn, dt, loops)
	irred := goir.FindIrreducibleCycleEntries(fn, dt)
	loopHeaders := make(map[ssa.BlockID]bool, len(loops)+len(irred))
	for _, L := range loops {
		loopHeaders[L.Header] = true
	}
	for h := range irred {
		loopHeaders[h] = true
	}

	ft := newFactsTable(fn)
	var pv *proveVerifier
	if goir.VerifyEnabled() {
		pv = newProveVerifier(fn, dt, rpo, loops, ivFacts)
	}
	slc := newSliceLoadScope(fn, dt, loops, irred)
	pls := newPureLoadScope(fn, !slc.enabled)
	if pls.enabled {
		ft.resolve = pls.resolve
	}
	eliminate := make(map[ssa.ValueID]bool)
	replaceTupleData := make(map[ssa.ValueID]ssa.ValueID)
	addFlags := make(map[ssa.ValueID]goir.ValueFlags)

	var dfs func(bid ssa.BlockID)
	dfs = func(bid ssa.BlockID) {
		mark := ft.push()
		defer ft.pop(mark)
		slcMark := slc.push()
		defer slc.pop(slcMark)
		plsMark := pls.push()
		defer pls.pop(plsMark)

		if bid != fn.EntryBlock() {
			if loopHeaders[bid] {
				if !slc.safeLoop[bid] {
					slc.clear()
				}
				pls.clear()
			} else {
				singlePred := hasSingleReachablePred(fn, dt, bid, dt.IDom(bid))
				if !singlePred && !mergePreservesSliceHeaders(fn, dt, bid) {
					slc.clear()
				}
				if !singlePred && pls.hasEntries() && !mergeIsStrictlyReadOnly(fn, dt, bid) {
					pls.clear()
				}
			}
		}

		// Apply loop induction variable facts on loop header entry.
		for _, ivf := range ivFacts[bid] {
			if ivf.hasMin {
				ft.tightenRange(ivf.iv, ivf.minVal, math.MaxInt64)
			} else if len(ivf.initVals) > 0 {
				minInit := int64(math.MaxInt64)
				allKnown := true
				for _, iv0 := range ivf.initVals {
					v0 := fn.Value(iv0)
					if v0.Op() != goir.OpConstInt && (v0.BlockID() == bid || !dt.Dominates(v0.BlockID(), bid)) {
						allKnown = false
						break
					}
					r, ok := ft.getRange(iv0)
					if !ok {
						allKnown = false
						break
					}
					if r.min < minInit {
						minInit = r.min
					}
				}
				if allKnown {
					ft.tightenRange(ivf.iv, minInit, math.MaxInt64)
				}
			}
			if ivf.hasMaxRel {
				ft.addRel(ivf.iv, ivf.maxRelVal, true, false)
			}
		}

		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)

			switch v.Op() {
			case goir.OpPhi:
				if !loopHeaders[bid] {
					ft.applyNonLoopPhi(fn, dt, bid, v)
				}

			case goir.OpAlloc, goir.OpHeapAlloc,
				goir.OpMapMake, goir.OpChanMake, goir.OpMakeClosure:
				ft.markNonNil(vid)

			case goir.OpGlobalAddr:
				if !v.HasFlag(goir.FlagExternWeak) && !externWeakGlobals[v.SymName()] {
					ft.markNonNil(vid)
				}

			case goir.OpFuncAddr:
				if !v.HasFlag(goir.FlagExternWeak) {
					if callee := pkg.Func(v.SymName()); !callee.Valid() || !callee.IsDecl() || !callee.IsWeak() {
						ft.markNonNil(vid)
					}
				}

			case goir.OpMakeIface:
				// Boxing a concrete value always produces a non-nil interface descriptor;
				// interface-to-interface conversion preserves nil unless src is proven non-nil.
				if v.NumArgs() >= 1 && (v.Arg(0).Type().Kind() != goir.TypeInterface || ft.isNonNil(v.ArgID(0))) {
					ft.markNonNil(vid)
				}

			case goir.OpSelectN:
				if v.NumArgs() == 1 && !v.IsMemory() {
					src := v.Arg(0)
					switch src.Op() {
					case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMapMake, goir.OpChanMake,
						goir.OpMakeClosure:
						if v.AuxInt() == 0 {
							ft.markNonNil(vid)
						}
					case goir.OpMakeIface:
						if v.AuxInt() == 0 && ft.isNonNil(src.ID()) {
							ft.markNonNil(vid)
						}
					case goir.OpSliceMake:
						// Only 2-arg allocation form make([]T, len, cap) proves 0 <= len <= cap
						// (3-arg form (ptr, len, cap) packs an explicit slice header).
						if v.AuxInt() == 0 && src.NumArgs() == 2 {
							lenID, capID := src.ArgID(0), src.ArgID(1)
							lv, cv := fn.Value(lenID), fn.Value(capID)
							if lv.Valid() && isSignedIntKind(lv.Type().Kind()) {
								ft.tightenRange(lenID, 0, math.MaxInt64)
								ft.recordNonNegAddOne(lenID)
								if lv.Type().Size() == pkg.WordSize() {
									ft.setSliceLen(vid, lenID)
								}
								if cv.Valid() && isSignedIntKind(cv.Type().Kind()) {
									ft.tightenRange(capID, 0, math.MaxInt64)
									if lv.Type().Size() == cv.Type().Size() {
										ft.addRel(lenID, capID, false, false)
									}
									if cv.Type().Size() == pkg.WordSize() {
										ft.setSliceCap(vid, capID)
									}
								}
							}
						}
					}
				}

			case goir.OpFieldAddr, goir.OpIndexAddr:
				if v.NumArgs() > 0 && ft.isNonNil(pls.resolve(v.ArgID(0))) {
					ft.markNonNil(vid)
				}
				if v.Op() == goir.OpIndexAddr && v.NumArgs() >= 2 {
					s := slc.resolveSlice(pls.resolve(v.ArgID(0)))
					idx := pls.resolve(v.ArgID(1))
					if lenVal, ok := ft.sliceLenOf[s]; ok && ft.isInBounds(idx, lenVal) {
						pv.check(ft, WitnessFlagInBounds, bid, vi, vid, idx, lenVal, ssa.NoValue)
						if !v.HasFlag(goir.FlagInBounds) {
							addFlags[vid] |= goir.FlagInBounds
						}
					}
				}

			case goir.OpStringIndex:
				if v.NumArgs() >= 2 {
					s := slc.resolveSlice(pls.resolve(v.ArgID(0)))
					idx := pls.resolve(v.ArgID(1))
					if lenVal, ok := ft.sliceLenOf[s]; ok && ft.isInBounds(idx, lenVal) {
						pv.check(ft, WitnessFlagInBounds, bid, vi, vid, idx, lenVal, ssa.NoValue)
						if !v.HasFlag(goir.FlagInBounds) {
							addFlags[vid] |= goir.FlagInBounds
						}
					}
				}

			case goir.OpSliceLen:
				ft.tightenRange(vid, 0, math.MaxInt64)
				if v.NumArgs() >= 1 {
					s := slc.resolveSlice(pls.resolve(v.ArgID(0)))
					if prev, ok := ft.sliceLenOf[s]; ok {
						if prev != vid {
							ft.addRel(vid, prev, false, false)
							ft.addRel(prev, vid, false, false)
						}
					} else {
						ft.setSliceLen(s, vid)
					}
					ft.applySubsliceLen(fn, v, s)
					if capVal, ok := ft.sliceCapOf[s]; ok {
						ft.addRel(vid, capVal, false, false)
					}
				}

			case goir.OpSliceCap:
				ft.tightenRange(vid, 0, math.MaxInt64)
				if v.NumArgs() >= 1 {
					s := slc.resolveSlice(pls.resolve(v.ArgID(0)))
					if prev, ok := ft.sliceCapOf[s]; ok {
						if prev != vid {
							ft.addRel(vid, prev, false, false)
							ft.addRel(prev, vid, false, false)
						}
					} else {
						ft.setSliceCap(s, vid)
					}
					if lenVal, ok := ft.sliceLenOf[s]; ok {
						ft.addRel(lenVal, vid, false, false)
					}
				}

			case goir.OpStringLen, goir.OpMapLen, goir.OpChanLen, goir.OpChanCap:
				ft.tightenRange(vid, 0, math.MaxInt64)
				if v.Op() == goir.OpStringLen && v.NumArgs() >= 1 {
					s := slc.resolveSlice(pls.resolve(v.ArgID(0)))
					if prev, ok := ft.sliceLenOf[s]; ok {
						if prev != vid {
							ft.addRel(vid, prev, false, false)
							ft.addRel(prev, vid, false, false)
						}
					} else {
						ft.setSliceLen(s, vid)
					}
				}

			case goir.OpAnd:
				if v.NumArgs() == 2 {
					a, c := v.Arg(0), v.Arg(1)
					if isUnsignedKind(v.Type().Kind()) {
						if c.Op() == goir.OpConstInt {
							u := unsignedConstVal(v.Type(), c.AuxInt())
							ft.tightenUintRange(vid, 0, u)
							if u <= math.MaxInt64 {
								ft.tightenRange(vid, 0, int64(u))
							}
						} else if a.Op() == goir.OpConstInt {
							u := unsignedConstVal(v.Type(), a.AuxInt())
							ft.tightenUintRange(vid, 0, u)
							if u <= math.MaxInt64 {
								ft.tightenRange(vid, 0, int64(u))
							}
						}
					} else if c.Op() == goir.OpConstInt && c.AuxInt() >= 0 {
						ft.tightenRange(vid, 0, c.AuxInt())
					} else if a.Op() == goir.OpConstInt && a.AuxInt() >= 0 {
						ft.tightenRange(vid, 0, a.AuxInt())
					}
				}

			case goir.OpRem:
				if v.NumArgs() == 2 {
					if isUnsignedKind(v.Type().Kind()) {
						if d := v.Arg(1); d.Op() == goir.OpConstInt {
							du := unsignedConstVal(v.Type(), d.AuxInt())
							if du > 0 {
								ft.tightenUintRange(vid, 0, du-1)
								if du-1 <= math.MaxInt64 {
									ft.tightenRange(vid, 0, int64(du-1))
								}
								ft.addRel(vid, v.ArgID(1), true, true)
							}
						}
					} else if ft.isNonNeg(v.ArgID(0)) {
						if d := v.Arg(1); d.Op() == goir.OpConstInt && d.AuxInt() > 0 {
							ft.tightenRange(vid, 0, d.AuxInt()-1)
							ft.addRel(vid, v.ArgID(1), true, false)
						}
					}
				}

			case goir.OpConvert:
				if v.NumArgs() == 1 {
					srcID := v.ArgID(0)
					srcT, dstT := v.Arg(0).Type(), v.Type()
					sk, dk := srcT.Kind(), dstT.Kind()
					switch {
					case isSignedIntKind(sk) && isSignedIntKind(dk) && dstT.Size() >= srcT.Size():
						if r, ok := ft.getRange(srcID); ok {
							ft.tightenRange(vid, r.min, r.max)
							if r.min >= 0 {
								ft.tightenUintRange(vid, uint64(r.min), uint64(r.max))
							}
						}
						ft.addRel(vid, srcID, false, false)
						ft.addRel(srcID, vid, false, false)
					case isUnsignedKind(sk) && isUnsignedKind(dk) && dstT.Size() >= srcT.Size():
						if ur, ok := ft.getUintRange(srcID); ok {
							ft.tightenUintRange(vid, ur.min, ur.max)
							if ur.max <= math.MaxInt64 {
								ft.tightenRange(vid, int64(ur.min), int64(ur.max))
							}
						}
						ft.addRel(vid, srcID, false, true)
						ft.addRel(srcID, vid, false, true)
					case isUnsignedKind(sk) && isSignedIntKind(dk) && dstT.Size() > srcT.Size():
						if ur, ok := ft.getUintRange(srcID); ok && ur.max <= math.MaxInt64 {
							ft.tightenRange(vid, int64(ur.min), int64(ur.max))
							ft.tightenUintRange(vid, ur.min, ur.max)
						}
						ft.addRel(vid, srcID, false, true)
						ft.addRel(srcID, vid, false, true)
						ft.addRel(vid, srcID, false, false)
						ft.addRel(srcID, vid, false, false)
					case isSignedIntKind(sk) && isUnsignedKind(dk) && dstT.Size() >= srcT.Size():
						if r, ok := ft.getRange(srcID); ok && r.min >= 0 {
							ft.tightenUintRange(vid, uint64(r.min), uint64(r.max))
							ft.tightenRange(vid, r.min, r.max)
							ft.addRel(vid, srcID, false, true)
							ft.addRel(srcID, vid, false, true)
						}
					}
				}

			case goir.OpAdd:
				if v.NumArgs() == 2 && isSignedIntKind(v.Type().Kind()) {
					maxS := maxSignedForType(v.Type())
					ra, okA := ft.getRange(v.ArgID(0))
					rb, okB := ft.getRange(v.ArgID(1))
					if okA && okB {
						if ra.min >= 0 && rb.min >= 0 && ra.max <= maxS-rb.max {
							ft.tightenRange(vid, ra.min+rb.min, ra.max+rb.max)
							if rb.min > 0 {
								ft.addRel(v.ArgID(0), vid, true, false)
							}
							if ra.min > 0 {
								ft.addRel(v.ArgID(1), vid, true, false)
							}
						}
					}
				} else if v.NumArgs() == 2 && isUnsignedKind(v.Type().Kind()) {
					if maxU, okT := typeUintRange(v.Type()); okT {
						ua, okA := ft.getUintRange(v.ArgID(0))
						ub, okB := ft.getUintRange(v.ArgID(1))
						if okA && okB && ua.max <= maxU.max-ub.max {
							ft.tightenUintRange(vid, ua.min+ub.min, ua.max+ub.max)
							if ua.max+ub.max <= math.MaxInt64 {
								ft.tightenRange(vid, int64(ua.min+ub.min), int64(ua.max+ub.max))
							}
							if ub.min > 0 {
								ft.addRel(v.ArgID(0), vid, true, true)
							}
							if ua.min > 0 {
								ft.addRel(v.ArgID(1), vid, true, true)
							}
						}
					}
				}

			case goir.OpSub:
				if v.NumArgs() == 2 && isSignedIntKind(v.Type().Kind()) {
					ra, okA := ft.getRange(v.ArgID(0))
					rb, okB := ft.getRange(v.ArgID(1))
					if okA && okB && rb.min >= 0 && ra.min >= rb.max {
						ft.tightenRange(vid, ra.min-rb.max, ra.max-rb.min)
						ft.addRel(vid, v.ArgID(0), rb.min > 0, false)
					}
				} else if v.NumArgs() == 2 && isUnsignedKind(v.Type().Kind()) {
					ua, okA := ft.getUintRange(v.ArgID(0))
					ub, okB := ft.getUintRange(v.ArgID(1))
					if okA && okB && ua.min >= ub.max {
						ft.tightenUintRange(vid, ua.min-ub.max, ua.max-ub.min)
						if ua.max-ub.min <= math.MaxInt64 {
							ft.tightenRange(vid, int64(ua.min-ub.max), int64(ua.max-ub.min))
						}
						ft.addRel(vid, v.ArgID(0), ub.min > 0, true)
					}
				}

			case goir.OpLoad:
				if v.NumArgs() >= 1 {
					ptr := v.ArgID(0)
					resPtr := pls.resolve(ptr)
					if ft.isNonNil(ptr) || ft.isNonNil(resPtr) {
						if !v.HasFlag(goir.FlagNonNil) {
							addFlags[vid] |= goir.FlagNonNil
						}
					} else {
						// Dereferencing ptr proves it non-nil for all dominated uses.
						ft.markNonNil(ptr)
						if resPtr != ptr {
							ft.markNonNil(resPtr)
						}
					}
					dataVal := vid
					elemT := v.Type()
					if isTupleWithTrailingMem(elemT) {
						elemT = elemT.TupleElem(0)
						dataVal = findLoadDataSelectN(b, vi, vid)
					}
					forwarded := false
					if slc.enabled && isForwardableSliceLoad(fn, v) && dataVal != ssa.NoValue {
						if prevData, ok := slc.lookup(ptr); ok {
							eliminate[vid] = true
							replaceTupleData[vid] = prevData
							slc.recordAlias(dataVal, prevData)
							pls.recordAlias(dataVal, prevData)
							forwarded = true
						} else {
							slc.set(ptr, dataVal)
						}
					}
					if !forwarded && pls.enabled && dataVal != ssa.NoValue && elemT.Valid() {
						key := pls.makeKey(ptr, elemT.ID())
						if prevData, ok := pls.lookup(key); ok {
							eliminate[vid] = true
							replaceTupleData[vid] = prevData
							pls.recordAlias(dataVal, prevData)
							slc.recordAlias(dataVal, prevData)
							propagateForwardedLoadFacts(ft, elemT, dataVal, prevData)
						} else {
							pls.set(key, dataVal)
						}
					}
				}

			case goir.OpStore:
				if v.NumArgs() >= 1 {
					ptr := v.ArgID(0)
					if ft.isNonNil(ptr) {
						if !v.HasFlag(goir.FlagNonNil) {
							addFlags[vid] |= goir.FlagNonNil
						}
					} else {
						// Dereferencing ptr proves it non-nil for all dominated uses.
						ft.markNonNil(ptr)
					}
				}

			case goir.OpIfaceCall, goir.OpCallIndirect:
				if v.NumArgs() >= 1 && !v.HasFlag(goir.FlagDirectCall) {
					callee := v.ArgID(0)
					if ft.isNonNil(callee) {
						if !v.HasFlag(goir.FlagNonNil) {
							addFlags[vid] |= goir.FlagNonNil
						}
					} else {
						// Executing a non-direct interface/closure call traps on nil,
						// proving callee non-nil for all dominated uses.
						ft.markNonNil(callee)
					}
				}

			case goir.OpNilCheck:
				if v.NumArgs() >= 1 {
					ptr := v.ArgID(0)
					resPtr := pls.resolve(ptr)
					if ft.isNonNil(ptr) || ft.isNonNil(resPtr) {
						nonNilArg := ptr
						if !ft.isNonNil(ptr) {
							nonNilArg = resPtr
						}
						pv.check(ft, WitnessNilCheck, bid, vi, vid, nonNilArg, ssa.NoValue, ssa.NoValue)
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant NilCheck %s on %s\n", fn.Sym(), vid, ptr)
						}
					} else {
						// Surviving NilCheck proves ptr non-nil for subsequent dominated ops.
						ft.markNonNil(ptr)
						if resPtr != ptr {
							ft.markNonNil(resPtr)
						}
					}
				}

			case goir.OpBoundsCheck:
				if v.NumArgs() >= 2 {
					idx, length := pls.resolve(v.ArgID(0)), pls.resolve(v.ArgID(1))
					canonLen := ft.resolveCanon(length)
					if ft.isInBounds(idx, length) || (canonLen != length && ft.isInBounds(idx, canonLen)) {
						provedLen := length
						if !ft.isInBounds(idx, length) {
							provedLen = canonLen
						}
						pv.check(ft, WitnessBoundsCheck, bid, vi, vid, idx, provedLen, ssa.NoValue)
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant BoundsCheck %s (%s < %s)\n", fn.Sym(), vid, idx, length)
						}
					} else {
						// Surviving BoundsCheck proves 0 <= idx < length for dominated ops.
						idxV := fn.Value(idx)
						lenV := fn.Value(length)
						unsigned := isUnsignedKind(idxV.Type().Kind())
						lenWasNonNeg := ft.isNonNeg(length)
						if !unsigned {
							ft.tightenRange(idx, 0, math.MaxInt64)
							minLen := int64(1)
							if rIdx, ok := ft.getRange(idx); ok && rIdx.min >= 0 && rIdx.min < math.MaxInt64 {
								if rIdx.min+1 > minLen {
									minLen = rIdx.min + 1
								}
							}
							ft.tightenRange(length, minLen, math.MaxInt64)
							ft.tightenUintRange(length, uint64(minLen), math.MaxUint64)
							if canonLen != length {
								ft.tightenRange(canonLen, minLen, math.MaxInt64)
								ft.tightenUintRange(canonLen, uint64(minLen), math.MaxUint64)
							}
						} else if uIdx, ok := ft.getUintRange(idx); ok && uIdx.min < math.MaxUint64 {
							minLen := uIdx.min + 1
							ft.tightenUintRange(length, minLen, math.MaxUint64)
							if minLen <= math.MaxInt64 {
								ft.tightenRange(length, int64(minLen), math.MaxInt64)
							}
							if canonLen != length {
								ft.tightenUintRange(canonLen, minLen, math.MaxUint64)
								if minLen <= math.MaxInt64 {
									ft.tightenRange(canonLen, int64(minLen), math.MaxInt64)
								}
							}
						}
						ft.addRel(idx, length, true, unsigned)
						if canonLen != length {
							ft.addRel(idx, canonLen, true, unsigned)
						}
						// Go BCE hint `_ = s[n-1]`: when idx == n - 1 with compatible
						// width (so minInt - 1 == maxInt cannot be < length), passing
						// BoundsCheck(n-1, length) unconditionally proves 1 <= n <= length.
						if nID, ok := extractSubOne(idxV); ok {
							idxT, lenT := idxV.Type(), lenV.Type()
							if idxT.Valid() && lenT.Valid() && idxT.Size() >= lenT.Size() {
								if !unsigned {
									if isSignedIntKind(idxT.Kind()) && isSignedIntKind(lenT.Kind()) && lenWasNonNeg {
										ft.tightenRange(nID, 1, maxSignedForType(idxT))
										ft.addRel(nID, length, false, false)
										if canonLen != length {
											ft.addRel(nID, canonLen, false, false)
										}
									}
								} else if isUnsignedKind(lenT.Kind()) || lenWasNonNeg {
									ft.tightenUintRange(nID, 1, math.MaxUint64)
									ft.addRel(nID, length, false, true)
									if canonLen != length {
										ft.addRel(nID, canonLen, false, true)
									}
								}
							}
						}
					}
				}

			case goir.OpSliceBoundsCheck:
				switch v.NumArgs() {
				case 2:
					high, limit := v.ArgID(0), v.ArgID(1)
					if ft.isSliceInBounds(ssa.NoValue, high, limit) {
						pv.check(ft, WitnessSliceBoundsCheck, bid, vi, vid, high, limit, ssa.NoValue)
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant SliceBoundsCheck %s (%s <= %s)\n", fn.Sym(), vid, high, limit)
						}
					} else {
						unsigned := isUnsignedKind(fn.Value(high).Type().Kind())
						if !unsigned {
							ft.tightenRange(high, 0, math.MaxInt64)
							ft.tightenRange(limit, 0, math.MaxInt64)
						}
						ft.addRel(high, limit, false, unsigned)
					}
				case 3:
					low, high, limit := v.ArgID(0), v.ArgID(1), v.ArgID(2)
					if ft.isSliceInBounds(low, high, limit) {
						pv.check(ft, WitnessSliceBoundsCheck, bid, vi, vid, low, high, limit)
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant SliceBoundsCheck %s (%s <= %s <= %s)\n", fn.Sym(), vid, low, high, limit)
						}
					} else {
						unsigned := isUnsignedKind(fn.Value(low).Type().Kind())
						if !unsigned {
							ft.tightenRange(low, 0, math.MaxInt64)
							ft.tightenRange(high, 0, math.MaxInt64)
							ft.tightenRange(limit, 0, math.MaxInt64)
						}
						ft.addRel(low, high, false, unsigned)
						ft.addRel(high, limit, false, unsigned)
					}
				}
			}

			// Invalidate cached slice/string header loads after ANY non-preserving
			// op (including OpCall, OpIfaceCall, OpCallIndirect, non-scalar-element
			// OpStore, OpAtomic, OpChan*, OpGoSpawn, OpDeferRun, etc.) so no case
			// in the switch above can ever silently bypass invalidation.
			if slc.enabled && !isSliceHeaderPreservingOp(v) {
				slc.clear()
			}
			if pls.enabled && !isStrictlyReadOnlyOp(v) {
				pls.clear()
			}
		}

		// Recurse into dominator-tree children, attaching branch facts when an edge
		// from bid uniquely dominates child.
		for _, child := range dt.Children(bid) {
			childMark := ft.push()
			if b.Kind() == goir.BlockIf && b.Succ(0) != b.Succ(1) && hasSingleReachablePred(fn, dt, child, bid) {
				if b.Succ(0) == child {
					ft.applyCond(b.Control(0), true)
				} else if b.Succ(1) == child {
					ft.applyCond(b.Control(0), false)
				}
			}
			dfs(child)
			ft.pop(childMark)
		}
	}

	dfs(fn.EntryBlock())
	if pv != nil && pv.err != nil {
		return pv.err
	}

	if len(eliminate) == 0 && len(addFlags) == 0 {
		return nil
	}

	// Fast path: only flag updates, zero CFG rebuild.
	if len(eliminate) == 0 {
		fb := fn.CloneInto(pkg)
		for vid, flags := range addFlags {
			fb.Value(vid).AddFlags(flags)
		}
		pkg.ReplaceFunc(fb)
		return pv.verifyPost(pkg, fn.Sym())
	}

	// Full RPO rebuild omitting eliminated checks and rewiring memory/data tokens cleanly.
	rebuildFuncWithoutChecks(pkg, fn, dt, eliminate, replaceTupleData, addFlags)
	return pv.verifyPost(pkg, fn.Sym())
}

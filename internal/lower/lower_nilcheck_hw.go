package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// implicitNilPageBytes matches Go's minZeroPage (4096): synchronous hardware
// dereferences within [0, 4096) trap on unmapped page 0 and are converted into
// nil-pointer dereference panics by the runtime fault handler.
const implicitNilPageBytes int64 = 4096

// supportsImplicitNilCheck is the single authority reporting whether the target
// OS/arch and lowering mode provide an unmapped page-0 [0, 4096) hardware guard
// with exact per-PC unwind metadata and no sanitizer load interception.
func supportsImplicitNilCheck(opts Options) bool {
	spec := opts.Target
	if spec == nil || opts.Sanitizer ||
		spec.IsWasm() || spec.IsBareMetal() || spec.IsEmbedded() || spec.IsFreestanding() {
		return false
	}
	switch spec.GOOS {
	case "darwin":
		return spec.GOARCH == "arm64"
	case "linux":
		return spec.GOARCH == "amd64" || spec.GOARCH == "arm64"
	case "windows":
		return spec.GOARCH == "amd64"
	default:
		return false
	}
}

// collectCCallbackTargets finds Go functions in pkg converted to native C
// callbacks (or defined with native C calling convention) so zero-guard C
// callback leaves retain explicit cold panic traps instead of page-0 faults.
func collectCCallbackTargets(pkg *goir.Package) map[string]bool {
	var targets map[string]bool
	add := func(sym string) {
		if sym == "" {
			return
		}
		if targets == nil {
			targets = make(map[string]bool)
		}
		targets[sym] = true
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		if fn.Sig().IsNativeFunc() {
			add(fn.Sym())
		}
		for bi := range fn.NumBlocks() {
			gb := fn.BlockAt(bi)
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				if v.Op() != goir.OpConvert || v.NumArgs() != 1 {
					continue
				}
				if v.Type().Kind() != goir.TypeFunc || !v.Type().IsNativeFunc() {
					continue
				}
				cur := v.Arg(0)
				for cur.Op() == goir.OpConvert && cur.NumArgs() == 1 {
					cur = cur.Arg(0)
				}
				if cur.Op() == goir.OpFuncAddr {
					add(cur.SymName())
				}
			}
		}
	}
	return targets
}

// ifaceCallFunOffset computes the byte offset of the target method slot inside
// abi.ITab and the interface's method count for an OpIfaceCall value.
func (fl *funcLowerer) ifaceCallFunOffset(v goir.Value) (funOff, methodIdx, nMethods int64) {
	nMethods = 1
	if v.NumArgs() > 0 {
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
	}
	return fl.tl.itabFunOffset() + methodIdx*fl.tl.wordSize, methodIdx, nMethods
}

// markGoNoInBounds marks id so GEPs derived from id omit LLVM's `inbounds`
// flag. Required whenever an explicit OpNilCheck(p) is absorbed by a hardware
// dereference through a derived FieldAddr/IndexAddr/PtrAdd so null+off never
// produces LLVM `gep inbounds null` poison.
func (fl *funcLowerer) markGoNoInBounds(id ssa.ValueID) {
	if int(id) < 0 || int(id) >= fl.goFn.NumValues() {
		return
	}
	if fl.goNoInBounds == nil {
		fl.goNoInBounds = make([]bool, fl.goFn.NumValues())
	}
	fl.goNoInBounds[id] = true
}

func (fl *funcLowerer) isGuaranteedNonNilLoadAddr(addr goir.Value) bool {
	if !addr.Valid() {
		return false
	}
	if _, ok := rootLocalAllocDataID(addr); ok {
		return true
	}
	if _, ok := fl.rootGlobalSym(addr); ok {
		return true
	}
	return false
}

// findGuaranteedZeroPageAccess reports whether nilCheck(ptrID) at gb.Value(pos)
// is immediately followed along a straight-line single-predecessor path (same
// block or up to 4 single-predecessor BlockPlain hops with no intervening side
// effect or trapping op) by a non-zero-sized OpLoad, OpStore, or OpCallIndirect
// whose accessed byte range [off, off+sz) lies strictly within [0, 4096),
// returning that paired op's ValueID so lowering marks it FlagVolatile.
func (fl *funcLowerer) findGuaranteedZeroPageAccess(
	bid ssa.BlockID,
	gb goir.Block,
	pos int,
	nilCheck goir.Value,
	ptrID ssa.ValueID,
	elided map[ssa.ValueID]bool,
	inReach []bool,
	isInLoop func(ssa.BlockID) bool,
) (ssa.ValueID, bool) {
	argV := nilCheck.Arg(0)
	if !argV.Valid() {
		return ssa.NoValue, false
	}
	switch argV.Type().Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr:
	case goir.TypeFunc:
		if argV.Type().IsNativeFunc() {
			return ssa.NoValue, false
		}
	default:
		return ssa.NoValue, false
	}
	switch argV.Op() {
	case goir.OpConstNil, goir.OpConstZero:
		return ssa.NoValue, false
	case goir.OpIfaceData:
		if isValueRecvWrapNilCheck(gb, pos, nilCheck, argV) {
			return ssa.NoValue, false
		}
	}

	type zeroPageBound struct {
		minOff int64
		maxOff int64
	}
	derivedOff := map[ssa.ValueID]zeroPageBound{ptrID: {0, 0}}
	var freshLocalAllocs map[ssa.ValueID]bool
	markDerivedNoInBounds := func() {
		for id := range derivedOff {
			fl.markGoNoInBounds(id)
		}
		cur := argV
		for depth := 0; depth < 8 && cur.Valid(); depth++ {
			switch cur.Op() {
			case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd:
				fl.markGoNoInBounds(cur.ID())
				if cur.NumArgs() == 0 {
					return
				}
				cur = cur.Arg(0)
			case goir.OpConvert:
				if cur.NumArgs() == 0 {
					return
				}
				cur = cur.Arg(0)
			default:
				return
			}
		}
	}

	curBID := bid
	curGB := gb
	startPos := pos + 1
	var seenBlks [4]ssa.BlockID
	for hop := range 4 {
		seenBlks[hop] = curBID
		for j := startPos; j < curGB.NumValues(); j++ {
			w := curGB.Value(j)
			switch w.Op() {
			case goir.OpFieldAddr:
				if w.NumArgs() >= 1 {
					if base, ok := derivedOff[w.ArgID(0)]; ok {
						argT := w.Arg(0).Type()
						fIdx := int(w.AuxInt())
						if argT.Kind() == goir.TypePointer && argT.Elem().Kind() == goir.TypeStruct &&
							fIdx >= 0 && fIdx < argT.Elem().NumFields() {
							off := argT.Elem().Field(fIdx).Offset
							if off >= 0 && base.maxOff <= implicitNilPageBytes-off {
								derivedOff[w.ID()] = zeroPageBound{base.minOff + off, base.maxOff + off}
							}
						}
					}
				}
			case goir.OpIndexAddr:
				if w.NumArgs() >= 2 {
					if base, ok := derivedOff[w.ArgID(0)]; ok {
						idxV := w.Arg(1)
						argT := w.Arg(0).Type()
						if argT.Kind() == goir.TypePointer {
							if idxV.Op() == goir.OpConstInt && idxV.AuxInt() >= 0 {
								stride := int64(-1)
								if argT.Elem().Kind() == goir.TypeArray {
									stride = argT.Elem().Elem().Size()
								} else if w.Type().Kind() == goir.TypePointer {
									stride = w.Type().Elem().Size()
								}
								if stride >= 0 {
									if stride == 0 {
										derivedOff[w.ID()] = base
									} else if idxV.AuxInt() <= (implicitNilPageBytes-base.maxOff)/stride {
										off := idxV.AuxInt() * stride
										derivedOff[w.ID()] = zeroPageBound{base.minOff + off, base.maxOff + off}
									}
								}
							} else if argT.Elem().Kind() == goir.TypeArray && (isInLoop == nil || !isInLoop(curBID)) {
								// Any intervening unchecked OpBoundsCheck already stopped the scan above,
								// so reaching OpIndexAddr on *[N]T guarantees 0 <= idx < N.
								// Skip inside natural loops so marking the indexed load volatile cannot
								// inhibit LLVM SROA/LICM/SLP vectorization after inlining (e.g. nbody).
								arrT := argT.Elem()
								n, elemSz := arrT.ArrayLen(), arrT.Elem().Size()
								if n > 0 && elemSz > 0 && (n-1) <= (implicitNilPageBytes-base.maxOff)/elemSz {
									derivedOff[w.ID()] = zeroPageBound{base.minOff, base.maxOff + (n-1)*elemSz}
								}
							}
						}
					}
				}
			case goir.OpPtrAdd:
				if w.NumArgs() >= 2 {
					if base, ok := derivedOff[w.ArgID(0)]; ok {
						offV := w.Arg(1)
						if offV.Op() == goir.OpConstInt && offV.AuxInt() >= 0 && offV.AuxInt() <= implicitNilPageBytes-base.maxOff {
							off := offV.AuxInt()
							derivedOff[w.ID()] = zeroPageBound{base.minOff + off, base.maxOff + off}
						}
					}
				}
			case goir.OpConvert:
				if w.NumArgs() == 0 {
					return ssa.NoValue, false
				}
				sk, dk := w.Arg(0).Type().Kind(), w.Type().Kind()
				if (sk == goir.TypePointer || sk == goir.TypeUnsafePtr) &&
					(dk == goir.TypePointer || dk == goir.TypeUnsafePtr) {
					if baseOff, ok := derivedOff[w.ArgID(0)]; ok {
						derivedOff[w.ID()] = baseOff
					}
					continue
				}
				if (sk == goir.TypeSlice && (dk == goir.TypeString || dk == goir.TypeArray || dk == goir.TypePointer)) ||
					(sk == goir.TypeString && dk == goir.TypeSlice) ||
					(isIntTypeKind(sk) && dk == goir.TypeString) ||
					(w.Type().IsNativeFunc() && sk == goir.TypeFunc) {
					return ssa.NoValue, false
				}
			case goir.OpAlloc:
				if allocT := fl.allocElemType(w); allocT.Valid() && allocT.Size() <= maxStackSlotBytes {
					if !w.Type().IsTuple() {
						if freshLocalAllocs == nil {
							freshLocalAllocs = make(map[ssa.ValueID]bool, 4)
						}
						freshLocalAllocs[w.ID()] = true
					}
					continue
				}
				return ssa.NoValue, false
			case goir.OpMemZero:
				if w.NumArgs() == 1 && w.Arg(0).Type().Kind() != goir.TypeSlice && freshLocalAllocs != nil {
					if root, ok := rootLocalAllocDataID(w.Arg(0)); ok && freshLocalAllocs[root] {
						continue
					}
				}
				return ssa.NoValue, false
			case goir.OpSliceMake:
				if w.NumArgs() == 3 {
					continue
				}
				return ssa.NoValue, false
			case goir.OpAtomic:
				if w.NumArgs() >= 1 {
					if bound, ok := derivedOff[w.ArgID(0)]; ok {
						resTypes := fl.dataResultTypes(w)
						var sz int64
						if w.NumArgs() == 1 && len(resTypes) == 1 {
							sz = resTypes[0].Size()
						} else if w.NumArgs() >= 2 && !w.Arg(1).Type().HasPointers() {
							sz = w.Arg(1).Type().Size()
						}
						if sz > 0 && bound.minOff >= 0 && bound.maxOff+sz <= implicitNilPageBytes {
							markDerivedNoInBounds()
							return w.ID(), true
						}
					}
				}
				return ssa.NoValue, false
			case goir.OpCall:
				if w.NumArgs() >= 1 {
					if bound, ok := derivedOff[w.ArgID(0)]; ok {
						if sz := inlineAtomicIntrinsicAccessSize(w, fl.tl.wordSize, fl.tl.addrSize); sz > 0 &&
							bound.minOff >= 0 && bound.maxOff+sz <= implicitNilPageBytes {
							markDerivedNoInBounds()
							return w.ID(), true
						}
					}
				}
				return ssa.NoValue, false
			case goir.OpStore:
				if w.NumArgs() >= 2 {
					if bound, ok := derivedOff[w.ArgID(0)]; ok {
						valT := w.Arg(1).Type()
						sz := valT.Size()
						if sz > 0 && !isLargeAggregate(valT) && bound.minOff >= 0 && bound.maxOff+sz <= implicitNilPageBytes {
							markDerivedNoInBounds()
							return w.ID(), true
						}
					}
					if freshLocalAllocs != nil {
						if root, ok := rootLocalAllocDataID(w.Arg(0)); ok && freshLocalAllocs[root] {
							continue
						}
					}
				}
				return ssa.NoValue, false
			case goir.OpLoad:
				if w.NumArgs() >= 1 {
					if bound, ok := derivedOff[w.ArgID(0)]; ok {
						resTypes := fl.dataResultTypes(w)
						if len(resTypes) == 1 {
							elemT := resTypes[0]
							sz := elemT.Size()
							if sz > 0 && !isLargeAggregate(elemT) && bound.minOff >= 0 && bound.maxOff+sz <= implicitNilPageBytes {
								markDerivedNoInBounds()
								return w.ID(), true
							}
						}
					}
					// Loads from provably non-nil local stack slots or globals
					// cannot fault or alter observable state.
					if fl.isGuaranteedNonNilLoadAddr(w.Arg(0)) {
						continue
					}
				}
				return ssa.NoValue, false
			case goir.OpCallIndirect:
				if !w.HasFlag(goir.FlagDirectCall) && w.NumArgs() >= 1 {
					if bound, ok := derivedOff[w.ArgID(0)]; ok && bound.minOff == 0 && bound.maxOff == 0 && !w.Arg(0).Type().IsNativeFunc() {
						markDerivedNoInBounds()
						return w.ID(), true
					}
				}
				return ssa.NoValue, false
			case goir.OpDiv, goir.OpRem:
				if w.NumArgs() < 2 {
					return ssa.NoValue, false
				}
				rhs := w.Arg(1)
				if rhs.Op() != goir.OpConstInt || rhs.AuxInt() == 0 ||
					(isSignedIntKind(w.Type().Kind()) && rhs.AuxInt() == -1) {
					return ssa.NoValue, false
				}
			case goir.OpNilCheck:
				if !w.HasFlag(goir.FlagNonNil) && !elided[w.ID()] {
					if w.NumArgs() == 0 || w.Arg(0).Type().Kind() == goir.TypeInterface || w.Arg(0).Op() == goir.OpIfaceData {
						return ssa.NoValue, false
					}
				}
			case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				if !w.HasFlag(goir.FlagInBounds) {
					return ssa.NoValue, false
				}
			case goir.OpShl, goir.OpShr:
				if w.NumArgs() < 2 {
					return ssa.NoValue, false
				}
				rhs := w.Arg(1)
				if isSignedIntKind(rhs.Type().Kind()) && !(rhs.Op() == goir.OpConstInt && rhs.AuxInt() >= 0) {
					return ssa.NoValue, false
				}
			case goir.OpSelectN:
				if w.AuxInt() == 0 && w.NumArgs() > 0 && w.Arg(0).Op() == goir.OpAlloc {
					if allocT := fl.allocElemType(w.Arg(0)); allocT.Valid() && allocT.Size() <= maxStackSlotBytes {
						if freshLocalAllocs == nil {
							freshLocalAllocs = make(map[ssa.ValueID]bool, 4)
						}
						freshLocalAllocs[w.ID()] = true
					}
				}
			case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
				goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
				goir.OpGlobalAddr, goir.OpFuncAddr,
				goir.OpMakeTuple,
				goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr, goir.OpSliceSub,
				goir.OpStringLen, goir.OpStringPtr,
				goir.OpIfaceType, goir.OpIfaceData,
				goir.OpAdd, goir.OpSub, goir.OpMul,
				goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot,
				goir.OpNeg, goir.OpNot,
				goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
			default:
				return ssa.NoValue, false
			}
		}
		if curGB.Kind() != goir.BlockPlain || curGB.NumSuccs() != 1 {
			break
		}
		nextID := curGB.Succ(0)
		cycled := false
		for k := 0; k <= hop; k++ {
			if seenBlks[k] == nextID {
				cycled = true
				break
			}
		}
		if cycled {
			break
		}
		nextGB := fl.goFn.Block(nextID)
		reachPreds := 0
		for pi := range nextGB.NumPreds() {
			p := nextGB.PredEdge(pi).Block()
			if int(p) < len(inReach) && inReach[p] {
				reachPreds++
			}
		}
		if reachPreds != 1 || (nextGB.NumValues() > 0 && nextGB.Value(0).Op() == goir.OpPhi) {
			break
		}
		curBID = nextID
		curGB = nextGB
		startPos = 0
	}
	return ssa.NoValue, false
}

// findGuaranteedZeroPageIfaceCall reports whether an explicit OpNilCheck(iface)
// is immediately followed along a straight-line single-predecessor path by an
// OpIfaceCall on the same interface whose itab.fun load lies within [0, 4096).
func (fl *funcLowerer) findGuaranteedZeroPageIfaceCall(
	bid ssa.BlockID,
	gb goir.Block,
	pos int,
	ifaceID ssa.ValueID,
	elided map[ssa.ValueID]bool,
	inReach []bool,
) (ssa.ValueID, bool) {
	curBID := bid
	curGB := gb
	startPos := pos + 1
	var seenBlks [4]ssa.BlockID
	for hop := range 4 {
		seenBlks[hop] = curBID
		for j := startPos; j < curGB.NumValues(); j++ {
			w := curGB.Value(j)
			switch w.Op() {
			case goir.OpIfaceCall:
				if w.NumArgs() >= 1 && w.ArgID(0) == ifaceID {
					if funOff, _, _ := fl.ifaceCallFunOffset(w); funOff+fl.tl.wordSize <= implicitNilPageBytes {
						return w.ID(), true
					}
				}
				return ssa.NoValue, false
			case goir.OpLoad:
				if w.NumArgs() >= 1 && fl.isGuaranteedNonNilLoadAddr(w.Arg(0)) {
					continue
				}
				return ssa.NoValue, false
			case goir.OpNilCheck:
				if !w.HasFlag(goir.FlagNonNil) && !elided[w.ID()] {
					return ssa.NoValue, false
				}
			case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				if !w.HasFlag(goir.FlagInBounds) {
					return ssa.NoValue, false
				}
			case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
				goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
				goir.OpGlobalAddr, goir.OpFuncAddr,
				goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpSelectN, goir.OpMakeTuple,
				goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr, goir.OpSliceSub,
				goir.OpStringLen, goir.OpStringPtr,
				goir.OpIfaceType, goir.OpIfaceData,
				goir.OpAdd, goir.OpSub, goir.OpMul,
				goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot,
				goir.OpNeg, goir.OpNot,
				goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
			default:
				return ssa.NoValue, false
			}
		}
		if curGB.Kind() != goir.BlockPlain || curGB.NumSuccs() != 1 {
			break
		}
		nextID := curGB.Succ(0)
		cycled := false
		for k := 0; k <= hop; k++ {
			if seenBlks[k] == nextID {
				cycled = true
				break
			}
		}
		if cycled {
			break
		}
		nextGB := fl.goFn.Block(nextID)
		reachPreds := 0
		for pi := range nextGB.NumPreds() {
			p := nextGB.PredEdge(pi).Block()
			if int(p) < len(inReach) && inReach[p] {
				reachPreds++
			}
		}
		if reachPreds != 1 || (nextGB.NumValues() > 0 && nextGB.Value(0).Op() == goir.OpPhi) {
			break
		}
		curBID = nextID
		curGB = nextGB
		startPos = 0
	}
	return ssa.NoValue, false
}

func isValueRecvWrapNilCheck(gb goir.Block, pos int, nilCheck, arg goir.Value) bool {
	if arg.NumArgs() < 1 || !arg.Type().Valid() || arg.Type().Kind() != goir.TypePointer ||
		!arg.Type().Elem().Valid() || !arg.Arg(0).Type().Valid() || arg.Arg(0).Type().Kind() != goir.TypeInterface {
		return false
	}
	if nilCheck.AuxSym() != 0 || arg.Arg(0).Type().NumMethods() == 1 {
		return true
	}
	recvName := arg.Type().Elem().Name()
	if recvName == "" {
		return false
	}
	recvPrefix := "(" + recvName + ")."
	loadTupleID, loadedID := ssa.NoValue, arg.ID()
	limit := min(pos+12, gb.NumValues())
	for fj := pos + 1; fj < limit; fj++ {
		fv := gb.Value(fj)
		switch fv.Op() {
		case goir.OpLoad:
			if fv.NumArgs() >= 1 && fv.ArgID(0) == arg.ID() {
				loadTupleID, loadedID = fv.ID(), fv.ID()
			}
		case goir.OpSelectN:
			if fv.AuxInt() == 0 && loadTupleID != ssa.NoValue && fv.NumArgs() >= 1 && fv.ArgID(0) == loadTupleID {
				loadedID = fv.ID()
			}
		case goir.OpCall:
			if fv.NumArgs() >= 1 && fv.ArgID(0) == loadedID && strings.HasPrefix(fv.SymName(), recvPrefix) {
				return true
			}
		}
	}
	return false
}

// markImplicitNilGuardVolatile marks the single lowered memory operation that
// absorbs an elided nil check with lir.FlagVolatile so LLVM cannot DCE it,
// sink it past branches, fold null dereferences to poison, or mark a
// dereferencing leaf function readonly.
func (fl *funcLowerer) markImplicitNilGuardVolatile(goOp goir.Op, beforeVals int) {
	for id, end := ssa.ValueID(beforeVals), fl.lirFn.NumValues(); int(id) < end; id++ {
		op := fl.lirFn.ValOp(id)
		switch goOp {
		case goir.OpLoad:
			if op == lir.OpLoad || op == lir.OpAtomicLoad || op == lir.OpMemmove {
				fl.lirFn.AddValueFlags(id, lir.FlagVolatile)
				return
			}
		case goir.OpStore:
			if op == lir.OpStore || op == lir.OpAtomicStore || op == lir.OpMemmove {
				fl.lirFn.AddValueFlags(id, lir.FlagVolatile)
			}
		case goir.OpAtomic, goir.OpCall:
			if op == lir.OpAtomicLoad || op == lir.OpAtomicStore || op == lir.OpAtomicRMW || op == lir.OpAtomicCmpXchg {
				fl.lirFn.AddValueFlags(id, lir.FlagVolatile)
				return
			}
		case goir.OpIfaceType:
			if op == lir.OpICmp {
				fl.lirFn.MutateValue(id, lir.OpConstInt, fl.tl.i1T, 1, "")
			} else if op == lir.OpLoad {
				fl.lirFn.AddValueFlags(id, lir.FlagVolatile)
				fl.stampPairedIfaceTypeNilCheckDebug(id, beforeVals)
				return
			}
		case goir.OpCallIndirect, goir.OpIfaceCall:
			if op == lir.OpLoad {
				fl.lirFn.AddValueFlags(id, lir.FlagVolatile)
				return
			}
		}
	}
}

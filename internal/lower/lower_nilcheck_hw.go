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

// findGuaranteedZeroPageAccess reports whether nilCheck(ptrID) at gb.Value(pos)
// is immediately followed in the same basic block (with no intervening side
// effect or trapping op) by a non-zero-sized OpLoad or OpStore whose accessed
// byte range [off, off+sz) lies strictly within [0, 4096), returning that
// paired memory op's ValueID so lowering marks it FlagVolatile (preventing
// LLVM from DCE'ing, sinking, or folding null dereferences to poison).
func (fl *funcLowerer) findGuaranteedZeroPageAccess(
	gb goir.Block,
	pos int,
	nilCheck goir.Value,
	ptrID ssa.ValueID,
	elided map[ssa.ValueID]bool,
) (ssa.ValueID, bool) {
	argV := nilCheck.Arg(0)
	if !argV.Valid() {
		return ssa.NoValue, false
	}
	switch argV.Type().Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr:
	default:
		return ssa.NoValue, false
	}
	switch argV.Op() {
	case goir.OpConstNil, goir.OpConstZero, goir.OpIfaceData,
		goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd:
		return ssa.NoValue, false
	}

	derivedOff := map[ssa.ValueID]int64{ptrID: 0}
	for j := pos + 1; j < gb.NumValues(); j++ {
		w := gb.Value(j)
		switch w.Op() {
		case goir.OpFieldAddr:
			if w.NumArgs() >= 1 {
				if baseOff, ok := derivedOff[w.ArgID(0)]; ok {
					argT := w.Arg(0).Type()
					fIdx := int(w.AuxInt())
					if argT.Kind() == goir.TypePointer && argT.Elem().Kind() == goir.TypeStruct &&
						fIdx >= 0 && fIdx < argT.Elem().NumFields() {
						derivedOff[w.ID()] = baseOff + argT.Elem().Field(fIdx).Offset
					}
				}
			}
		case goir.OpIndexAddr:
			if w.NumArgs() >= 2 {
				if baseOff, ok := derivedOff[w.ArgID(0)]; ok {
					idxV := w.Arg(1)
					argT := w.Arg(0).Type()
					if idxV.Op() == goir.OpConstInt && idxV.AuxInt() >= 0 &&
						argT.Kind() == goir.TypePointer && argT.Elem().Kind() == goir.TypeArray {
						off := baseOff + idxV.AuxInt()*argT.Elem().Elem().Size()
						if off >= 0 {
							derivedOff[w.ID()] = off
						}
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
		case goir.OpStore:
			if w.NumArgs() >= 2 {
				if off, ok := derivedOff[w.ArgID(0)]; ok {
					valT := w.Arg(1).Type()
					sz := valT.Size()
					if sz > 0 && off >= 0 && off+sz <= implicitNilPageBytes {
						return w.ID(), true
					}
				}
			}
			return ssa.NoValue, false
		case goir.OpLoad:
			if w.NumArgs() >= 1 {
				if off, ok := derivedOff[w.ArgID(0)]; ok {
					resTypes := fl.dataResultTypes(w)
					if len(resTypes) == 1 {
						elemT := resTypes[0]
						sz := elemT.Size()
						largeOK := !isLargeAggregate(elemT) || fl.preAllocSlot[w.ID()] != 0
						if sz > 0 && largeOK && off >= 0 && off+sz <= implicitNilPageBytes {
							return w.ID(), true
						}
					}
				}
			}
			return ssa.NoValue, false
		case goir.OpNilCheck:
			if !w.HasFlag(goir.FlagNonNil) && !elided[w.ID()] {
				// Another plain pointer nil check produces the identical nil-deref
				// panic; only interface or OpIfaceData checks (rtPanicWrap) act as
				// panic-ordering barriers.
				if w.NumArgs() == 0 || w.Arg(0).Type().Kind() == goir.TypeInterface || w.Arg(0).Op() == goir.OpIfaceData {
					return ssa.NoValue, false
				}
			}
		case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
			if !w.HasFlag(goir.FlagInBounds) {
				return ssa.NoValue, false
			}
		case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
			goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
			goir.OpGlobalAddr, goir.OpFuncAddr,
			goir.OpSelectN, goir.OpMakeTuple,
			goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr,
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
	return ssa.NoValue, false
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
		case goir.OpCallIndirect, goir.OpIfaceCall:
			if op == lir.OpLoad {
				fl.lirFn.AddValueFlags(id, lir.FlagVolatile)
				return
			}
		}
	}
}

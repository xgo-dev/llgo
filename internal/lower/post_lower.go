package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// postLowerValue applies targeted post-lowering adjustments right after a
// GoIR value lowers into LIR instructions [beforeVals, fl.lirFn.NumValues()):
//  1. Registers standalone uintptr -> unsafe.Pointer (OpIntToPtr) results as
//     GC roots when no BaseOf provenance exists.
//  2. Rewrites runtime.panicAssert to runtime.rtPanicAssertIface(srcRTTI, want, tab)
//     when asserting/converting from a non-empty interface.
//  3. Rewrites devirtualized value-receiver nil checks (OpNilCheck on
//     OpIfaceData) to runtime.rtPanicWrap(recvRTTI, methPtr, methLen).
func (fl *funcLowerer) postLowerValue(gb goir.Block, vi int, v goir.Value, beforeVals int) {
	if fl.implicitNilGuard[v.ID()] {
		fl.markImplicitNilGuardVolatile(v.Op(), beforeVals)
	}
	switch v.Op() {
	case goir.OpConvert:
		if lid, ok := fl.valMap[v.ID()]; ok && fl.lirFn.Value(lid).Op == lir.OpIntToPtr {
			if _, hasBase := fl.meta.rootInput.BaseOf[lid]; !hasBase {
				if rt := fl.dataResultTypes(v); len(rt) > 0 && rt[0].HasPointers() {
					fl.registerGCRoot(lid, rt[0].ID())
				}
			}
		}
	case goir.OpTypeAssert, goir.OpMakeIface:
		if v.NumArgs() >= 1 {
			if st := v.Arg(0).Type(); st.Valid() && st.Kind() == goir.TypeInterface && !st.IsEmptyInterface() {
				for id, end := ssa.ValueID(beforeVals), fl.lirFn.NumValues(); int(id) < end; id++ {
					if lv := fl.lirFn.Value(id); lv.Op == lir.OpCall && lv.AuxSym == "runtime.panicAssert" && lv.NumArgs() == 3 {
						wantArg, tabArg := lv.ArgID(0), lv.ArgID(2)
						srcRTTI := fl.lirFn.AddValue(fl.entryBlk[0], lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), st))
						fl.lirFn.SetValueAuxSym(id, "runtime.rtPanicAssertIface")
						fl.lirFn.SetValueArgs(id, srcRTTI, wantArg, tabArg)
					}
				}
			}
		}
	case goir.OpNilCheck:
		if v.NumArgs() < 1 || !v.Arg(0).Valid() || v.Arg(0).Op() != goir.OpIfaceData || v.Arg(0).NumArgs() < 1 {
			return
		}
		arg := v.Arg(0)
		if !arg.Type().Valid() || arg.Type().Kind() != goir.TypePointer || !arg.Type().Elem().Valid() || !arg.Arg(0).Type().Valid() || arg.Arg(0).Type().Kind() != goir.TypeInterface {
			return
		}
		checkID := ssa.NoValue
		for id, end := ssa.ValueID(beforeVals), fl.lirFn.NumValues(); int(id) < end; id++ {
			if lv := fl.lirFn.Value(id); lv.Op == lir.OpCall && (lv.AuxSym == "runtime.panicNil" || lv.AuxSym == "runtime.checkNil") {
				checkID = id
				break
			}
		}
		if checkID == ssa.NoValue {
			return
		}
		recvT, ifcT := arg.Type().Elem(), arg.Arg(0).Type()
		meth, recvPrefix := "", "("+recvT.Name()+")."
		if v.AuxSym() != 0 {
			meth = v.SymName()
		}
		// Match the exact SSA unboxed-receiver chain (OpIfaceData -> OpLoad -> optional
		// OpSelectN(0) -> OpCall) over a small bounded window rather than scanning the block.
		loadTupleID, loadedID := ssa.NoValue, arg.ID()
		limit := min(vi+12, gb.NumValues())
		for fj := vi + 1; fj < limit && meth == "" && recvT.Name() != ""; fj++ {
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
					meth = fv.SymName()[len(recvPrefix):]
				}
			}
		}
		if meth == "" && ifcT.NumMethods() == 1 {
			meth = ifcT.Method(0).Name
		}
		if meth == "" {
			return
		}
		b0 := fl.entryBlk[0]
		recvRTTI := fl.lirFn.AddValue(b0, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), recvT))
		methPtr := fl.lirFn.AddValue(b0, lir.OpSymAddr, fl.tl.ptrT, 0, fl.pl.internStringLit(meth))
		methLen := fl.lirFn.AddValue(b0, lir.OpConstInt, fl.tl.wordT, int64(len(meth)), "")
		fl.lirFn.SetValueAuxSym(checkID, "runtime.rtPanicWrap")
		fl.lirFn.SetValueArgs(checkID, recvRTTI, methPtr, methLen)
	}
}

const (
	hugeLoopFreeInitOptSizeThreshold = 1000
	hugeLoopFreeInitOptNoneThreshold = 32768
	hugeLoopFreeOptNoneValues        = 16384
)

// newStaticIfaceSymResolvers returns memoized RTTI type-descriptor and itab
// symbol resolvers for Stage 6.1a staticdata lowering so large homogeneous
// interface tables (e.g. []color.Color) compute each canonical SHA-256 symbol
// name at most once per package.
func newStaticIfaceSymResolvers(pkgPath string) (func(goir.Type) string, func(goir.Type, goir.Type) string) {
	type itabKey struct {
		iface, concrete goir.TypeID
	}
	var typeCache map[goir.TypeID]string
	var itabCache map[itabKey]string
	resolveType := func(t goir.Type) string {
		if sym, ok := typeCache[t.ID()]; ok {
			return sym
		}
		sym := reflectdata.TypeSymbol(pkgPath, t)
		if typeCache == nil {
			typeCache = make(map[goir.TypeID]string, 16)
		}
		typeCache[t.ID()] = sym
		return sym
	}
	resolveITab := func(iface, concrete goir.Type) string {
		k := itabKey{iface: iface.ID(), concrete: concrete.ID()}
		if sym, ok := itabCache[k]; ok {
			return sym
		}
		sym := reflectdata.ITabSymbol(iface, concrete)
		if itabCache == nil {
			itabCache = make(map[itabKey]string, 16)
		}
		itabCache[k] = sym
		return sym
	}
	return resolveType, resolveITab
}

// faultUWTableAttr returns the unwind-table attribute required under
// runtime/debug.SetPanicOnFault for spec. On Darwin ARM64, the driver already
// disables shrink-wrapping (-enable-shrink-wrap=false) and preserves frame
// pointers on non-leaf functions, so uwtable(sync) preserves full fault
// unwinding while allowing Apple Mach-O compact unwind instead of falling back
// to DWARF __eh_frame on epilogue CFI.
func faultUWTableAttr(spec *target.Spec) lir.FuncAttr {
	if spec != nil && spec.IsDarwin() && (strings.EqualFold(spec.GOARCH, "arm64") || spec.Caps().Has(target.CapAArch64)) {
		return lir.AttrUWTableSync
	}
	return lir.AttrUWTableAsync
}

func hugeLoopFreeInitAttr(pkgPath string, fn goir.Func) lir.FuncAttr {
	if !fn.IsDefined() || !isLowerInitSym(pkgPath, fn.Sym()) || fn.NumValues() <= hugeLoopFreeInitOptSizeThreshold {
		return 0
	}
	if goFuncHasLoop(fn) {
		return 0
	}
	if fn.NumValues() > hugeLoopFreeInitOptNoneThreshold {
		return lir.AttrNoInline | lir.AttrOptNone | lir.AttrCold
	}
	return lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
}

func hugeLoopFreeOptAttr(pkg *goir.Package, fn goir.Func) lir.FuncAttr {
	if !fn.IsDefined() {
		return 0
	}
	if attr := hugeLoopFreeInitAttr(pkg.PkgPath(), fn); attr != 0 {
		return attr
	}
	if isLowerInitSym(pkg.PkgPath(), fn.Sym()) || pkg.Policy().IsRuntimePkg() || fn.NumValues() <= hugeLoopFreeOptNoneValues {
		return 0
	}
	if pkg.IsPGOHot(fn.Sym()) || goFuncHasLoop(fn) {
		return 0
	}
	return lir.AttrNoInline | lir.AttrOptNone | lir.AttrCold
}

func isLowerPureVarInitSym(pkgPath, sym string) bool {
	if pkgPath == "" {
		return false
	}
	rest, ok := strings.CutPrefix(sym, pkgPath+".init$v")
	if !ok || len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

func isPkgVarInitFuncSym(pkgPath, sym string) bool {
	return sym == pkgPath+".init" ||
		strings.HasPrefix(sym, pkgPath+".init$p") ||
		isLowerPureVarInitSym(pkgPath, sym)
}

func isLowerInitSym(pkgPath, sym string) bool {
	if sym == pkgPath+".init" || isLowerPureVarInitSym(pkgPath, sym) {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.' || strings.HasPrefix(rest, "$p")
	}
	return false
}

func (fl *funcLowerer) coerceToWord(goVal goir.Value, lirVal ssa.ValueID) ssa.ValueID {
	k := goVal.Type().Kind()
	sw := intBitWidth(k, fl.tl.wordSize)
	dw := fl.tl.wordSize * 8
	if sw == dw {
		return lirVal
	}
	if sw < dw {
		if isSignedIntKind(k) {
			return fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, fl.tl.wordT, 0, "", lirVal)
		}
		return fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.wordT, 0, "", lirVal)
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, fl.tl.wordT, 0, "", lirVal)
}

func (fl *funcLowerer) coerceToI64(goVal goir.Value, lirVal ssa.ValueID, signed bool) ssa.ValueID {
	sw := intBitWidth(goVal.Type().Kind(), fl.tl.wordSize)
	if sw == 64 {
		return lirVal
	}
	if signed {
		return fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, fl.tl.i64T, 0, "", lirVal)
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.i64T, 0, "", lirVal)
}

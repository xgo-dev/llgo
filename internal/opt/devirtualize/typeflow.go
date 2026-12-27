package devirtualize

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func resolveConcreteMakeIface(fn goir.Func, v goir.Value, constLive []bool, depth int) (goir.Type, bool) {
	if !v.Valid() || depth > 4 {
		return goir.Type{}, false
	}
	if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() && v.AuxInt() == 0 {
		v = v.Arg(0)
	}
	switch v.Op() {
	case goir.OpMakeIface:
		var concT goir.Type
		if v.AuxType() != 0 {
			concT, _ = v.AuxTypeHandle()
		}
		if !concT.Valid() && v.NumArgs() > 0 {
			concT = v.Arg(0).Type()
		}
		if concT.Valid() && concT.Kind() != goir.TypeInterface {
			return concT, true
		}
		return goir.Type{}, false
	case goir.OpPhi:
		if v.IsMemory() || v.NumArgs() == 0 {
			return goir.Type{}, false
		}
		blk := fn.Block(v.BlockID())
		var common goir.Type
		for pi := range v.NumArgs() {
			if pi < blk.NumPreds() && int(blk.Pred(pi)) < len(constLive) && !constLive[blk.Pred(pi)] {
				continue
			}
			got, ok := resolveConcreteMakeIface(fn, v.Arg(pi), constLive, depth+1)
			if !ok {
				return goir.Type{}, false
			}
			if !common.Valid() {
				common = got
			} else if !common.Identical(got) {
				return goir.Type{}, false
			}
		}
		return common, common.Valid()
	default:
		return goir.Type{}, false
	}
}

func candidateMethodSyms(concT goir.Type, slotKey string) []string {
	lp := strings.IndexByte(slotKey, '(')
	if lp <= 0 {
		return nil
	}
	mname := slotKey[:lp]
	wantPkg := ""
	if dot := strings.LastIndexByte(mname, '.'); dot >= 0 {
		wantPkg = mname[:dot]
		mname = mname[dot+1:]
	}
	if mname == "" {
		return nil
	}
	pkgOfNamed := func(name string) string {
		if dot := strings.LastIndexByte(name, '.'); dot > 0 {
			return name[:dot]
		}
		return ""
	}
	if concT.Kind() == goir.TypePointer {
		elemName := concT.Elem().Name()
		if elemName == "" {
			return nil
		}
		if wantPkg != "" && pkgOfNamed(elemName) != wantPkg {
			return nil
		}
		return []string{
			"(*" + elemName + ")." + mname,
			"(" + elemName + ")." + mname,
		}
	}
	tname := concT.Name()
	if tname == "" {
		return nil
	}
	if wantPkg != "" && pkgOfNamed(tname) != wantPkg {
		return nil
	}
	return []string{"(" + tname + ")." + mname}
}

func receiverFactorySym(recv goir.Value) (string, bool) {
	if !recv.Valid() {
		return "", false
	}
	if recv.Op() == goir.OpSelectN && recv.NumArgs() == 1 {
		src := recv.Arg(0)
		if src.Op() == goir.OpCall {
			return src.SymName(), src.SymName() != ""
		}
	}
	return "", false
}

func staticFuncArgSym(arg goir.Value) (string, bool) {
	if !arg.Valid() {
		return "", false
	}
	switch arg.Op() {
	case goir.OpFuncAddr:
		sym := arg.SymName()
		return sym, sym != ""
	case goir.OpMakeClosure:
		if arg.NumArgs() == 0 {
			sym := arg.SymName()
			return sym, sym != ""
		}
	}
	return "", false
}

// resolveHigherOrderCallee resolves a higher-order callee body for caller-local
// specialization. Cross-package bodies MUST pass the exact same IPA
// InlineCandidate + FuncBodyHash gate as internal/inline so every cloned
// cross-package body is covered by ProgramFacts.SliceHash and integrity-checked.
func resolveHigherOrderCallee(
	pkg *goir.Package,
	sym string,
	facts *ipa.ProgramFacts,
	readBody func(string) (goir.Func, bool),
) (goir.Func, bool, bool) {
	if f := pkg.Func(sym); f.Valid() {
		return f, false, true
	}
	if readBody == nil || facts == nil {
		return goir.Func{}, true, false
	}
	cand, recorded := facts.InlineCandidate(sym)
	if !recorded || cand.InlineBodyHash == ([32]byte{}) {
		return goir.Func{}, true, false
	}
	f, ok := readBody(sym)
	if !ok || !f.Valid() || !f.IsDefined() {
		return goir.Func{}, true, false
	}
	if goir.FuncBodyHash(f) != cand.InlineBodyHash {
		return goir.Func{}, true, false
	}
	return f, true, true
}

func hasCompatibleIndirectCallOnParams(
	pkg *goir.Package,
	fn goir.Func,
	staticParams map[int]string,
	readBody func(string) (goir.Func, bool),
) bool {
	found := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCallIndirect && v.NumArgs() > 0 {
				calleeVal := v.Arg(0)
				if calleeVal.Op() == goir.OpParam {
					if cbSym, ok := staticParams[int(calleeVal.AuxInt())]; ok {
						if !isIndirectRewriteSigCompatible(pkg, v, cbSym, readBody) {
							return false
						}
						found = true
					}
				}
			}
		}
	}
	return found
}

func isIndirectRewriteSigCompatible(
	pkg *goir.Package,
	call goir.Value,
	targetSym string,
	readBody func(string) (goir.Func, bool),
) bool {
	callee := pkg.Func(targetSym)
	if !callee.Valid() && readBody != nil {
		if f, ok := readBody(targetSym); ok && f.Valid() {
			callee = f
		}
	}
	if !callee.Valid() {
		return false
	}
	sig := callee.Sig()
	if sig.NumParams() != call.NumArgs()-1 {
		return false
	}
	for i := range sig.NumParams() {
		if !sig.Param(i).Identical(call.Arg(i + 1).Type()) {
			return false
		}
	}
	nRes := 0
	if call.Type().IsTuple() {
		nRes = call.Type().NumTupleElems() - 1
	}
	if sig.NumResults() != nRes {
		return false
	}
	for i := range nRes {
		if !sig.Result(i).Identical(call.Type().TupleElem(i)) {
			return false
		}
	}
	return true
}

func sigMatchesDirectCall(callee goir.Func, call goir.Value) bool {
	sig := callee.Sig()
	if sig.NumParams() != call.NumArgs() {
		return false
	}
	for i := range sig.NumParams() {
		if !sig.Param(i).Identical(call.Arg(i).Type()) {
			return false
		}
	}
	nRes := 0
	if call.Type().IsTuple() {
		nRes = call.Type().NumTupleElems() - 1
	}
	if sig.NumResults() != nRes {
		return false
	}
	for i := range nRes {
		if !sig.Result(i).Identical(call.Type().TupleElem(i)) {
			return false
		}
	}
	return true
}

// resolveMethodTarget resolves targetSym's concrete function signature (from
// pkg or readBody), verifies exact parameter/result compatibility with call,
// and ensures the receiver type can be mapped into pkg (either structurally or
// via unsafe.Pointer for cross-package pointer receivers, which share identical
// single-pointer PhysPtr ABI). Returns (recvType, crossPkg, true) on success.
func resolveMethodTarget(
	pkg *goir.Package,
	call goir.Value,
	targetSym string,
	readBody func(string) (goir.Func, bool),
	tIdx *goir.TypeMapper,
) (recvType goir.Type, crossPkg bool, ok bool) {
	if call.NumArgs() < 1 {
		return goir.Type{}, false, false
	}
	callee := pkg.Func(targetSym)
	if !callee.Valid() {
		if readBody == nil {
			return goir.Type{}, false, false
		}
		f, found := readBody(targetSym)
		if !found || !f.Valid() {
			return goir.Type{}, false, false
		}
		callee = f
		crossPkg = true
	}
	if callee.IsNoInterface() {
		return goir.Type{}, false, false
	}
	sig := callee.Sig()
	if sig.NumParams() != call.NumArgs() {
		return goir.Type{}, false, false
	}
	// Non-receiver args must match target method signature identically.
	for i := 1; i < sig.NumParams(); i++ {
		if !sig.Param(i).Identical(call.Arg(i).Type()) {
			return goir.Type{}, false, false
		}
	}
	nRes := 0
	if call.Type().IsTuple() {
		nRes = call.Type().NumTupleElems() - 1
	}
	if sig.NumResults() != nRes {
		return goir.Type{}, false, false
	}
	for i := range nRes {
		if !sig.Result(i).Identical(call.Type().TupleElem(i)) {
			return goir.Type{}, false, false
		}
	}
	recvT := sig.Param(0)
	if crossPkg && !tIdx.CanMap(recvT) && recvT.Kind() != goir.TypePointer {
		return goir.Type{}, false, false
	}
	return recvT, crossPkg, true
}

// isDirectIfaceReceiver reports whether a method receiver of type t is stored
// directly in the interface data word without heap-box indirection (matching
// Stage 6 lowerMakeIface / lowerTypeAssert). Non-direct value receivers (such
// as structs, scalars, slices, strings, and arrays) are boxed behind *T in the
// interface data word and MUST be unboxed via OpIfaceData<*T> + OpLoad<T>.
func isDirectIfaceReceiver(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan:
		return true
	case goir.TypeFunc:
		return !t.IsNativeFunc()
	}
	return false
}

// isProvenNonNilIface reports whether ifc is provably a non-nil interface value
// (constructed by OpMakeIface boxing a concrete non-interface value).
func isProvenNonNilIface(ifc goir.Value) bool {
	if !ifc.Valid() {
		return false
	}
	if ifc.Op() == goir.OpSelectN && ifc.NumArgs() == 1 && !ifc.IsMemory() && ifc.AuxInt() == 0 {
		ifc = ifc.Arg(0)
	}
	if ifc.Op() != goir.OpMakeIface {
		return false
	}
	if ifc.AuxType() != 0 {
		if t, ok := ifc.AuxTypeHandle(); ok {
			return t.Kind() != goir.TypeInterface
		}
	}
	if ifc.NumArgs() > 0 {
		return ifc.Arg(0).Type().Kind() != goir.TypeInterface
	}
	return false
}

func mapTypeForSpec(idx *goir.TypeMapper, want goir.Type, crossPkg bool) (goir.TypeID, bool) {
	tid, err := idx.MapType(want, crossPkg, nil)
	return tid, err == nil
}

func mapReceiverTypeID(idx *goir.TypeMapper, recvType goir.Type, crossPkg bool) goir.TypeID {
	if crossPkg && recvType.Kind() == goir.TypePointer {
		if id, ok := idx.Lookup(recvType); ok {
			return id
		}
		if recvType.Elem().Name() != "" {
			return idx.FindOrAddBasicType(goir.TypeUnsafePtr)
		}
	}
	if tid, ok := mapTypeForSpec(idx, recvType, crossPkg); ok {
		return tid
	}
	if crossPkg && recvType.Kind() == goir.TypePointer {
		return idx.FindOrAddBasicType(goir.TypeUnsafePtr)
	}
	panic("devirtualize: pre-verified receiver type failed to map into package")
}

func typeDescSym(methodSym string) string {
	if strings.HasPrefix(methodSym, "(") {
		if idx := strings.LastIndex(methodSym, ")."); idx > 1 {
			return "$type." + methodSym[1:idx]
		}
	}
	return "$type." + methodSym
}

// hasNamedTypeDesc reports whether guarded `$type.<recv>` RTTI lookup matches
// reflectdata.TypeSymbolForReceiver (which only covers named types and pointers
// to named types, not anonymous composite types like `struct{...}`).
func hasNamedTypeDesc(recvType goir.Type, methodSym string) bool {
	if !recvType.Valid() {
		return false
	}
	base := recvType
	if base.Kind() == goir.TypePointer {
		base = base.Elem()
		if !base.Valid() {
			return false
		}
	}
	if base.Name() == "" {
		switch base.Kind() {
		case goir.TypePointer, goir.TypeStruct, goir.TypeArray, goir.TypeSlice,
			goir.TypeMap, goir.TypeChan, goir.TypeFunc, goir.TypeInterface:
			return false
		}
	}
	if strings.HasPrefix(methodSym, "(") {
		if idx := strings.LastIndex(methodSym, ")."); idx > 1 {
			recv := strings.TrimPrefix(methodSym[1:idx], "*")
			if recv == "" || strings.ContainsAny(recv, "{} \t") {
				return false
			}
			return true
		}
	}
	return false
}

func canMapFuncTypesIntoPkg(idx *goir.TypeMapper, fn goir.Func) bool {
	memo := make(map[goir.TypeID]bool, 16)
	check := func(want goir.Type) bool {
		if !want.Valid() {
			return false
		}
		if res, ok := memo[want.ID()]; ok {
			return res
		}
		res := idx.CanMap(want)
		memo[want.ID()] = res
		return res
	}
	sig := fn.Sig()
	for pi := range sig.NumParams() {
		if !check(sig.Param(pi)) {
			return false
		}
	}
	for ri := range sig.NumResults() {
		if !check(sig.Result(ri)) {
			return false
		}
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Type().IsTuple() {
				for ei := range v.Type().NumTupleElems() {
					if !check(v.Type().TupleElem(ei)) {
						return false
					}
				}
			} else if !check(v.Type()) {
				return false
			}
			if v.Op().UsesAuxType() && v.AuxType() != 0 {
				t, ok := v.AuxTypeHandle()
				if !ok || !check(t) {
					return false
				}
			}
		}
	}
	return true
}

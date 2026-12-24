package devirtualize

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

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
// and ensures the receiver type can be mapped into pkg without fabricating
// unsafe.Pointer. Returns (recvType, crossPkg, true) on success.
func resolveMethodTarget(
	pkg *goir.Package,
	call goir.Value,
	targetSym string,
	readBody func(string) (goir.Func, bool),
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
	if crossPkg && !canMapType(pkg, recvT) {
		return goir.Type{}, false, false
	}
	return recvT, crossPkg, true
}

func mapReceiverTypeID(pkg *goir.Package, recvType goir.Type, crossPkg bool) goir.TypeID {
	tid, ok := mapTypeForSpec(pkg, recvType, crossPkg)
	if !ok {
		panic("devirtualize: pre-verified receiver type failed to map into package")
	}
	return tid
}

func findOrAddBasicType(pkg *goir.Package, kind goir.TypeKind) goir.TypeID {
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		t := pkg.Type(id)
		if t.Kind() == kind && t.Name() == "" {
			return id
		}
	}
	return pkg.AddBasicType(kind)
}

func typeDescSym(methodSym string) string {
	if strings.HasPrefix(methodSym, "(") {
		if idx := strings.LastIndex(methodSym, ")."); idx > 1 {
			return "$type." + methodSym[1:idx]
		}
	}
	return "$type." + methodSym
}

func resolveAuxTypeHandle(fn goir.Func, v goir.Value) (goir.Type, bool) {
	wantID := v.AuxType()
	check := func(t goir.Type) (goir.Type, bool) {
		if !t.Valid() {
			return goir.Type{}, false
		}
		if t.ID() == wantID {
			return t, true
		}
		switch t.Kind() {
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray, goir.TypeChan, goir.TypeVector:
			if t.Elem().ID() == wantID {
				return t.Elem(), true
			}
		case goir.TypeMap:
			if t.Key().ID() == wantID {
				return t.Key(), true
			}
			if t.Elem().ID() == wantID {
				return t.Elem(), true
			}
		case goir.TypeTuple:
			for i := range t.NumTupleElems() {
				et := t.TupleElem(i)
				if et.ID() == wantID {
					return et, true
				}
				if et.Kind() == goir.TypePointer || et.Kind() == goir.TypeSlice {
					if et.Elem().ID() == wantID {
						return et.Elem(), true
					}
				}
			}
		}
		return goir.Type{}, false
	}
	if t, ok := check(v.Type()); ok {
		return t, true
	}
	for ai := range v.NumArgs() {
		if t, ok := check(v.Arg(ai).Type()); ok {
			return t, true
		}
	}
	sig := fn.Sig()
	for pi := range sig.NumParams() {
		if t, ok := check(sig.Param(pi)); ok {
			return t, true
		}
	}
	for ri := range sig.NumResults() {
		if t, ok := check(sig.Result(ri)); ok {
			return t, true
		}
	}
	return goir.Type{}, false
}

func canMapFuncTypesIntoPkg(pkg *goir.Package, fn goir.Func) bool {
	sig := fn.Sig()
	for pi := range sig.NumParams() {
		if !canMapType(pkg, sig.Param(pi)) {
			return false
		}
	}
	for ri := range sig.NumResults() {
		if !canMapType(pkg, sig.Result(ri)) {
			return false
		}
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Type().IsTuple() {
				for ei := range v.Type().NumTupleElems() {
					if !canMapType(pkg, v.Type().TupleElem(ei)) {
						return false
					}
				}
			} else if !canMapType(pkg, v.Type()) {
				return false
			}
			if opUsesAuxType(v.Op()) && v.AuxType() != 0 {
				t, ok := resolveAuxTypeHandle(fn, v)
				if !ok || !canMapType(pkg, t) {
					return false
				}
			}
		}
	}
	return true
}

func canMapType(pkg *goir.Package, want goir.Type) bool {
	if !want.Valid() {
		return false
	}
	if want.IsMemory() {
		return true
	}
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		if pkg.Type(id).Identical(want) {
			return true
		}
	}
	if want.Name() != "" {
		return false
	}
	switch want.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return true
	case goir.TypePointer, goir.TypeSlice, goir.TypeArray:
		return canMapType(pkg, want.Elem())
	case goir.TypeMap:
		return canMapType(pkg, want.Key()) && canMapType(pkg, want.Elem())
	case goir.TypeFunc:
		for i := range want.NumParams() {
			if !canMapType(pkg, want.Param(i)) {
				return false
			}
		}
		for i := range want.NumResults() {
			if !canMapType(pkg, want.Result(i)) {
				return false
			}
		}
		return true
	}
	return false
}

func mapTypeForSpec(pkg *goir.Package, want goir.Type, crossPkg bool) (goir.TypeID, bool) {
	if !crossPkg {
		return want.ID(), true
	}
	if want.IsMemory() {
		return pkg.MemType(), true
	}
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		if pkg.Type(id).Identical(want) {
			return id, true
		}
	}
	if want.Name() != "" {
		return 0, false
	}
	switch want.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return pkg.AddBasicType(want.Kind()), true
	case goir.TypePointer:
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddPointerType(et), true
	case goir.TypeSlice:
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddSliceType(et), true
	case goir.TypeArray:
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddArrayType(et, want.ArrayLen()), true
	case goir.TypeMap:
		kt, ok := mapTypeForSpec(pkg, want.Key(), true)
		if !ok {
			return 0, false
		}
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddMapType(kt, et), true
	case goir.TypeFunc:
		params := make([]goir.TypeID, want.NumParams())
		for i := range want.NumParams() {
			pt, ok := mapTypeForSpec(pkg, want.Param(i), true)
			if !ok {
				return 0, false
			}
			params[i] = pt
		}
		results := make([]goir.TypeID, want.NumResults())
		for i := range want.NumResults() {
			rt, ok := mapTypeForSpec(pkg, want.Result(i), true)
			if !ok {
				return 0, false
			}
			results[i] = rt
		}
		return pkg.AddFuncType(params, results, want.CallConv(), want.IsVariadic()), true
	}
	return 0, false
}

func opUsesAuxSym(op goir.Op) bool {
	switch op {
	case goir.OpConstString, goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpGoSpawn,
		goir.OpIfaceCall, goir.OpMakeClosure, goir.OpDeferPush, goir.OpCall,
		goir.OpForeignCall, goir.OpPyCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic:
		return true
	}
	return false
}

func opUsesAuxType(op goir.Op) bool {
	switch op {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpConvert, goir.OpSliceMake,
		goir.OpMapMake, goir.OpChanMake, goir.OpMakeIface, goir.OpTypeAssert:
		return true
	}
	return false
}

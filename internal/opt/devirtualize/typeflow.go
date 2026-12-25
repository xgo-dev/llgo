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
// and ensures the receiver type can be mapped into pkg (either structurally or
// via unsafe.Pointer for cross-package pointer receivers, which share identical
// single-pointer PhysPtr ABI). Returns (recvType, crossPkg, true) on success.
func resolveMethodTarget(
	pkg *goir.Package,
	call goir.Value,
	targetSym string,
	readBody func(string) (goir.Func, bool),
	tIdx *pkgTypeIndex,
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
	if crossPkg && !tIdx.canMapType(recvT) && recvT.Kind() != goir.TypePointer {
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

type typeBucketKey struct {
	kind goir.TypeKind
	name string
}

// pkgTypeIndex indexes pkg's types by (TypeKind, Name) bucket plus unnamed
// basic and pointer tables so repeated cross-package type queries avoid
// O(V * T) linear scans across pkg.NumTypes().
type pkgTypeIndex struct {
	pkg     *goir.Package
	indexed int
	buckets map[typeBucketKey][]goir.TypeID
	basic   map[goir.TypeKind]goir.TypeID
	ptrOf   map[goir.TypeID]goir.TypeID
}

func newPkgTypeIndex(pkg *goir.Package) *pkgTypeIndex {
	idx := &pkgTypeIndex{
		pkg:     pkg,
		buckets: make(map[typeBucketKey][]goir.TypeID, pkg.NumTypes()),
		basic:   make(map[goir.TypeKind]goir.TypeID, 16),
		ptrOf:   make(map[goir.TypeID]goir.TypeID, 16),
	}
	idx.sync()
	return idx
}

func (idx *pkgTypeIndex) sync() {
	n := idx.pkg.NumTypes()
	for id := goir.TypeID(idx.indexed); int(id) < n; id++ {
		t := idx.pkg.Type(id)
		k := typeBucketKey{kind: t.Kind(), name: t.Name()}
		idx.buckets[k] = append(idx.buckets[k], id)
		if t.Name() == "" {
			switch t.Kind() {
			case goir.TypePointer:
				elemID := t.Elem().ID()
				if _, ok := idx.ptrOf[elemID]; !ok {
					idx.ptrOf[elemID] = id
				}
			case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
				goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
				goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
				goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
				if _, ok := idx.basic[t.Kind()]; !ok {
					idx.basic[t.Kind()] = id
				}
			}
		}
	}
	idx.indexed = n
}

func (idx *pkgTypeIndex) lookup(want goir.Type) (goir.TypeID, bool) {
	idx.sync()
	if want.Name() == "" {
		if id, ok := idx.basic[want.Kind()]; ok {
			return id, true
		}
	}
	k := typeBucketKey{kind: want.Kind(), name: want.Name()}
	for _, id := range idx.buckets[k] {
		if idx.pkg.Type(id).Identical(want) {
			return id, true
		}
	}
	return 0, false
}

func (idx *pkgTypeIndex) findOrAddBasicType(kind goir.TypeKind) goir.TypeID {
	idx.sync()
	if id, ok := idx.basic[kind]; ok {
		return id
	}
	id := idx.pkg.AddBasicType(kind)
	idx.sync()
	return id
}

func (idx *pkgTypeIndex) findOrAddPointerType(elemTID goir.TypeID) goir.TypeID {
	idx.sync()
	if id, ok := idx.ptrOf[elemTID]; ok {
		return id
	}
	id := idx.pkg.AddPointerType(elemTID)
	idx.sync()
	return id
}

func (idx *pkgTypeIndex) mapReceiverTypeID(recvType goir.Type, crossPkg bool) goir.TypeID {
	if tid, ok := idx.mapTypeForSpec(recvType, crossPkg); ok {
		return tid
	}
	if crossPkg && recvType.Kind() == goir.TypePointer {
		return idx.findOrAddBasicType(goir.TypeUnsafePtr)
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

func (idx *pkgTypeIndex) canMapFuncTypesIntoPkg(fn goir.Func) bool {
	memo := make(map[goir.TypeID]bool, 16)
	check := func(want goir.Type) bool {
		if !want.Valid() {
			return false
		}
		if res, ok := memo[want.ID()]; ok {
			return res
		}
		res := idx.canMapType(want)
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

func (idx *pkgTypeIndex) canMapType(want goir.Type) bool {
	if !want.Valid() {
		return false
	}
	if want.IsMemory() {
		return true
	}
	if _, ok := idx.lookup(want); ok {
		return true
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
		return idx.canMapType(want.Elem())
	case goir.TypeMap:
		return idx.canMapType(want.Key()) && idx.canMapType(want.Elem())
	case goir.TypeFunc:
		for i := range want.NumParams() {
			if !idx.canMapType(want.Param(i)) {
				return false
			}
		}
		for i := range want.NumResults() {
			if !idx.canMapType(want.Result(i)) {
				return false
			}
		}
		return true
	}
	return false
}

func (idx *pkgTypeIndex) mapTypeForSpec(want goir.Type, crossPkg bool) (goir.TypeID, bool) {
	if !crossPkg {
		return want.ID(), true
	}
	if want.IsMemory() {
		return idx.pkg.MemType(), true
	}
	if id, ok := idx.lookup(want); ok {
		return id, true
	}
	if want.Name() != "" {
		return 0, false
	}
	switch want.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return idx.findOrAddBasicType(want.Kind()), true
	case goir.TypePointer:
		et, ok := idx.mapTypeForSpec(want.Elem(), true)
		if !ok {
			return 0, false
		}
		return idx.findOrAddPointerType(et), true
	case goir.TypeSlice:
		et, ok := idx.mapTypeForSpec(want.Elem(), true)
		if !ok {
			return 0, false
		}
		id := idx.pkg.AddSliceType(et)
		idx.sync()
		return id, true
	case goir.TypeArray:
		et, ok := idx.mapTypeForSpec(want.Elem(), true)
		if !ok {
			return 0, false
		}
		id := idx.pkg.AddArrayType(et, want.ArrayLen())
		idx.sync()
		return id, true
	case goir.TypeMap:
		kt, ok := idx.mapTypeForSpec(want.Key(), true)
		if !ok {
			return 0, false
		}
		et, ok := idx.mapTypeForSpec(want.Elem(), true)
		if !ok {
			return 0, false
		}
		id := idx.pkg.AddMapType(kt, et)
		idx.sync()
		return id, true
	case goir.TypeFunc:
		params := make([]goir.TypeID, want.NumParams())
		for i := range want.NumParams() {
			pt, ok := idx.mapTypeForSpec(want.Param(i), true)
			if !ok {
				return 0, false
			}
			params[i] = pt
		}
		results := make([]goir.TypeID, want.NumResults())
		for i := range want.NumResults() {
			rt, ok := idx.mapTypeForSpec(want.Result(i), true)
			if !ok {
				return 0, false
			}
			results[i] = rt
		}
		id := idx.pkg.AddFuncType(params, results, want.CallConv(), want.IsVariadic())
		idx.sync()
		return id, true
	}
	return 0, false
}

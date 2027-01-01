package reflectdata

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) isDirectIface(t goir.Type) bool {
	return goir.IsDirectIface(t)
}

func (e *emitter) abiKind(t goir.Type) uint8 {
	var k uint8
	if int(t.Kind()) < len(goirToABIKind) {
		k = goirToABIKind[t.Kind()]
	}
	if e.goMinor <= 25 && e.isDirectIface(t) {
		k |= abiKindDirectIface
	}
	return k
}

func (e *emitter) abiMapTypeSize() int64 {
	ws := e.wordSize
	if e.goMinor >= 27 {
		return alignUp(e.abiTypeSize+10*ws+4, ws)
	}
	return alignUp(e.abiTypeSize+7*ws+4, ws)
}

func (e *emitter) kindDescriptorSize(k goir.TypeKind) int64 {
	cs, ws := e.abiTypeSize, e.wordSize
	switch k {
	case goir.TypeStruct, goir.TypeInterface:
		return cs + 4*ws
	case goir.TypePointer, goir.TypeSlice, goir.TypeFunc:
		return cs + ws
	case goir.TypeArray:
		return cs + 3*ws
	case goir.TypeChan:
		return cs + 2*ws
	case goir.TypeMap:
		return e.abiMapTypeSize()
	default:
		return cs
	}
}

func (e *emitter) ptrBytes(t goir.Type) int64 {
	if !t.Valid() || !t.HasPointers() {
		return 0
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan, goir.TypeString, goir.TypeSlice:
		return e.wordSize
	case goir.TypeFunc:
		if t.IsNativeFunc() {
			return 0
		}
		return e.wordSize
	case goir.TypeInterface:
		return 2 * e.wordSize
	case goir.TypeArray:
		if t.ArrayLen() == 0 {
			return 0
		}
		if ep := e.ptrBytes(t.Elem()); ep > 0 {
			return (t.ArrayLen()-1)*t.Elem().Size() + ep
		}
		return 0
	case goir.TypeStruct:
		var maxEnd int64
		for i := range t.NumFields() {
			if fp := e.ptrBytes(t.FieldType(i)); fp > 0 {
				maxEnd = max(maxEnd, t.Field(i).Offset+fp)
			}
		}
		return maxEnd
	default:
		return 0
	}
}

func (e *emitter) markGCBitmap(t goir.Type, baseOff int64, bits []byte) {
	goir.VisitPtrWords(t, baseOff, e.wordSize, func(w int64) {
		if w >= 0 && int(w/8) < len(bits) {
			bits[w/8] |= 1 << (w % 8)
		}
	})
}

func isComparable(t goir.Type) bool {
	if !isDataType(t) {
		return false
	}
	switch t.Kind() {
	case goir.TypeSlice, goir.TypeMap, goir.TypeFunc, goir.TypeVector:
		return false
	case goir.TypeArray:
		return isComparable(t.Elem())
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if !isComparable(t.FieldType(i)) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func isRegularMemory(t goir.Type) bool {
	if !isComparable(t) {
		return false
	}
	switch t.Kind() {
	case goir.TypeFloat32, goir.TypeFloat64, goir.TypeComplex64, goir.TypeComplex128, goir.TypeString, goir.TypeInterface:
		return false
	case goir.TypeArray, goir.TypeVector:
		return isRegularMemory(t.Elem())
	case goir.TypeStruct:
		var off int64
		for i := range t.NumFields() {
			f, ft := t.Field(i), t.FieldType(i)
			if f.Name == "_" || f.Offset != off || !isRegularMemory(ft) {
				return false
			}
			off += ft.Size()
		}
		return off == t.Size()
	default:
		return true
	}
}

func algMayPanic(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeInterface:
		return true
	case goir.TypeArray, goir.TypeVector:
		return t.ArrayLen() > 0 && algMayPanic(t.Elem())
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" && algMayPanic(t.FieldType(i)) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func typeDeclPkgPath(t goir.Type) string {
	if !t.Valid() {
		return ""
	}
	if name := t.Name(); name != "" {
		pkgPath, _ := parseNamedTypeIdentity(name)
		return pkgPath
	}
	if t.Kind() == goir.TypeUnsafePtr {
		return "unsafe"
	}
	if t.Kind() == goir.TypePointer {
		if elem := t.Elem(); elem.Valid() && elem.Name() != "" {
			pkgPath, _ := parseNamedTypeIdentity(elem.Name())
			return pkgPath
		}
	}
	switch t.Kind() {
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if p := t.Field(i).PkgPath; p != "" {
				return p
			}
		}
	case goir.TypeInterface:
		for i := range t.NumMethods() {
			if p := t.Method(i).PkgPath; p != "" {
				return p
			}
		}
	}
	return ""
}

func (e *emitter) internGCData(bitmap []byte) string {
	if len(bitmap) == 0 {
		return ""
	}
	var sym string
	if len(bitmap) <= 16 {
		sym = "rtti.gcdata." + hex.EncodeToString(bitmap)
	} else {
		sum := sha256.Sum256(bitmap)
		sym = "rtti.gcdata.sha." + hex.EncodeToString(sum[:12])
	}
	if !e.seenGlobals[sym] {
		e.addGlobalIfNew(lir.Global{
			Sym:         sym,
			TypeID:      e.cgu.AddArrayType(e.i8T, int64(len(bitmap))),
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       1,
			Data:        bitmap,
		})
	}
	return sym
}

func (e *emitter) isMethodReachable(m concreteMethod) bool {
	if m.promoted != nil {
		if m.promoted.isIface {
			return true
		}
		if e.opts.MethodCallable != nil {
			return e.opts.MethodCallable(m.promoted.targetSym)
		}
		if e.liveFuncs != nil && e.pkg.Func(m.promoted.targetSym).IsDefined() {
			return e.liveFuncs[m.promoted.targetSym]
		}
		return true
	}
	if e.opts.MethodCallable != nil {
		return e.opts.MethodCallable(m.sym)
	}
	if e.liveFuncs != nil && e.pkg.Func(m.sym).IsDefined() {
		return e.liveFuncs[m.sym]
	}
	return true
}

func (e *emitter) filterUncommonMethods(ms []concreteMethod, keepMethods bool) []concreteMethod {
	if !keepMethods || len(ms) == 0 {
		return nil
	}
	closedDemand := e.useDemandDriven() && !e.opts.OpenWorldTypelinks
	if !e.opts.PruneMethodTables {
		if closedDemand && (e.opts.MethodCallable != nil || e.liveFuncs != nil) {
			var methods []concreteMethod
			for _, m := range ms {
				if e.isMethodReachable(m) {
					methods = append(methods, m)
				}
			}
			return methods
		}
		return ms
	}
	if e.opts.KeepMethodMetadata {
		// Under Level 1 (PruneMethodTables + KeepMethodMetadata), reflect
		// only observes exported methods on concrete types (ExportedMethods)
		// and live interface methods (Implements/assertions in LiveMethodNames).
		var methods []concreteMethod
		for _, m := range ms {
			if isExportedName(m.name) || e.isLiveConcreteMethod(m) {
				methods = append(methods, m)
			}
		}
		return methods
	}
	if len(e.opts.LiveMethodNames) > 0 {
		var methods []concreteMethod
		for _, m := range ms {
			if e.isLiveConcreteMethod(m) && (!closedDemand || e.isMethodReachable(m)) {
				methods = append(methods, m)
			}
		}
		return methods
	}
	return nil
}

// isTypeReflectObservable reports whether t's descriptor metadata (concrete
// methods, PtrToThis, ArrayType.Slice) can be observed by reflect under
// closed-world analysis.
func (e *emitter) isTypeReflectObservable(t goir.Type) bool {
	if e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil {
		return true
	}
	if !t.Valid() {
		return false
	}
	if e.isLeafOrSummaryVisible(t) {
		return true
	}
	return t.Kind() == goir.TypePointer && e.isLeafOrSummaryVisible(t.Elem())
}

func (e *emitter) emitTypeDescriptor(t goir.Type) error {
	e.ensureTypes()
	if e.shouldSkipOptInjectedForeignType(t) {
		return nil
	}
	desc := e.typeDesc(t)
	sym := e.typeSym(t)
	if prev, exists := e.symCanonical[sym]; exists {
		if prev != desc {
			return fmt.Errorf("reflectdata: RTTI symbol collision %q between %q and %q", sym, prev, desc)
		}
		return nil
	}
	if e.seenGlobals[sym] {
		return nil
	}
	e.symCanonical[sym] = desc
	e.emittedTypes = append(e.emittedTypes, t)

	ws, cs := e.wordSize, e.abiTypeSize
	ptrData := e.ptrBytes(t)

	var gcDataSym string
	if ptrData > 0 {
		nBytes := max(((ptrData+ws-1)/ws+7)/8, 1)
		bitmap := make([]byte, nBytes)
		e.markGCBitmap(t, 0, bitmap)
		gcDataSym = e.internGCData(bitmap)
	}

	// Compiler-synthesized internal auxiliary structs (defer state/node,
	// multi-return tuples, closure capture envs, select/map-iter buffers) and
	// pointers to them are never compared, hashed, or observed by reflect: emit
	// a minimal GC-only descriptor with zero eq/hash, zero $fields, zero *T,
	// and zero typelinks overhead. Under DemandDriven, a synthetic-shape struct
	// that was actually demanded by a real RTTI op (e.g. a user struct literal
	// boxed into any) retains full RTTI, while unambiguous compiler-only aux
	// types ($deferState, $deferNode*, empty-name fields) always emit minimal.
	if e.isMinimalOnlyAuxType(t) {
		b := newTypeDescBuilder(e, cs)
		align := uint8(max(t.Align(), 1))
		b.writeABITypeHeader(t.Size(), ptrData, typeHash32(desc), 0, align, align, e.abiKind(t), "", gcDataSym, "", false)
		b.finish(sym, lir.VisHidden)
		return nil
	}

	nameText := formatGoTypeString(t, e.pkgNames, nil)
	e.recordTypeForTypelinks(t, sym, nameText)

	var eqValSym string
	if isComparable(t) {
		eqValSym = e.ensureEqFuncVal(t)
		if !e.opts.DemandDriven {
			_ = e.ensureHashFuncVal(t)
		}
	}

	var tflag uint8
	if t.Name() != "" || isPredeclaredBasicType(t) {
		tflag |= tflagNamed
	}
	if isRegularMemory(t) {
		tflag |= tflagRegularMemory
	}
	if e.goMinor >= 26 && e.isDirectIface(t) {
		tflag |= tflagDirectIface
	}
	if t.IsNotInHeap() {
		tflag |= tflagNotInHeap
	}

	typeObservable := e.isTypeReflectObservable(t)
	keepMethods := typeObservable || (t.Name() == "" && t.Kind() != goir.TypePointer && !e.shouldDropStructFields(t))
	var methods []concreteMethod
	if t.Kind() != goir.TypeInterface {
		methods = e.filterUncommonMethods(e.concreteMethodsFor(t), keepMethods)
	}
	declPkgPath := typeDeclPkgPath(t)
	hasUncommon := len(methods) > 0 || (tflag&tflagNamed != 0 && declPkgPath != "")
	if hasUncommon {
		tflag |= tflagUncommon
	}

	kindEnd := e.kindDescriptorSize(t.Kind())
	fixedEnd := kindEnd
	var uncommonOff int64
	if hasUncommon {
		uncommonOff = fixedEnd
		fixedEnd += 16 // sizeof(abi.UncommonType)
	}
	var funcTypesOff int64
	if t.Kind() == goir.TypeFunc {
		funcTypesOff = fixedEnd
		fixedEnd += int64(t.NumParams()+t.NumResults()) * ws
	}
	var methodsOff int64
	if len(methods) > 0 {
		methodsOff = fixedEnd
		fixedEnd += int64(len(methods)) * 16 // sizeof(abi.Method)
	}
	var imethodsOff int64
	if t.Kind() == goir.TypeInterface && t.NumMethods() > 0 && e.useRel32RTTI() {
		imethodsOff = fixedEnd
		fixedEnd += int64(t.NumMethods()) * e.imethodSz
	}

	isDeclPkg := declPkgPath != "" && declPkgPath == e.pkg.PkgPath()
	isAuthoritativeMethods := typeObservable && e.opts.KeepMethodMetadata && e.pkg.PkgPath() != "runtime" &&
		len(methods) > 0 && isDeclPkg
	var ptrToThisSym string
	ptrHasMethods := false
	if pt, ok := e.ptrToType[e.typeDesc(t)]; ok && !isInternalAuxType(pt) {
		ptrHasMethods = len(e.concreteMethodsFor(pt)) > 0
		var linkPtr bool
		switch {
		case !e.useDemandDriven():
			linkPtr = e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil ||
				e.isLeafOrSummaryVisible(pt) ||
				(ptrHasMethods && e.isLeafOrSummaryVisible(t))
		case e.opts.OpenWorldTypelinks:
			linkPtr = ptrHasMethods || e.demandQueued[pt.ID()]
		default:
			linkPtr = e.opts.TypelinkVisible == nil ||
				e.isLeafOrSummaryVisible(pt) ||
				(ptrHasMethods && e.isLeafOrSummaryVisible(t))
		}
		if linkPtr {
			ptrToThisSym = e.typeSym(pt)
			e.enqueueType(pt)
		}
	} else if t.Kind() != goir.TypePointer && t.Kind() != goir.TypeInterface {
		ptrToThisSym = e.maybeEmitSyntheticPtrType(t, methods, typeObservable, isDeclPkg, isAuthoritativeMethods)
		ptrHasMethods = ptrToThisSym != ""
	}
	isWeakAuthoritative := isAuthoritativeMethods ||
		(e.opts.KeepAuthoritativeMethodTypes && e.pkg.PkgPath() != "runtime" && isDeclPkg &&
			t.Kind() != goir.TypeInterface &&
			(len(e.concreteMethodsFor(t)) > 0 || (ptrToThisSym != "" && ptrHasMethods)))

	b := newTypeDescBuilder(e, fixedEnd)
	align := uint8(max(t.Align(), 1))
	b.writeABITypeHeader(
		t.Size(), ptrData, typeHash32(desc),
		tflag, align, align, e.abiKind(t),
		eqValSym, gcDataSym, nameText, isTypeNameExported(t),
	)

	// Kind-specific abi.*Type extension starting at offset cs.
	switch t.Kind() {
	case goir.TypePointer:
		b.putPtr(cs, e.typeSym(t.Elem()))
		e.enqueueType(t.Elem())

	case goir.TypeSlice:
		b.putPtr(cs, e.typeSym(t.Elem()))
		e.enqueueType(t.Elem())

	case goir.TypeArray:
		elem := t.Elem()
		b.putPtr(cs, e.typeSym(elem))
		e.enqueueType(elem)
		arrTypelink := (e.opts.OpenWorldTypelinks && (e.typelinkOwned == nil || e.typelinkOwned[t.ID()])) ||
			(!e.opts.OpenWorldTypelinks && (e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(t)))
		var sliceSym string
		if st, ok := e.sliceToElem[e.typeDesc(elem)]; ok {
			sliceSym = e.typeSym(st)
			e.enqueueType(st)
			if arrTypelink && !e.opts.SkipTypelinks {
				e.recordEmittedTypeSym(sliceSym, formatGoTypeString(st, e.pkgNames, nil))
			}
		} else if isDataType(elem) {
			sliceSym = e.emitSyntheticSliceType(elem, arrTypelink)
		}
		b.putPtr(cs+ws, sliceSym)
		e.putWord(b.buf[cs+2*ws:cs+3*ws], uint64(t.ArrayLen()))

	case goir.TypeChan:
		b.putPtr(cs, e.typeSym(t.Elem()))
		e.enqueueType(t.Elem())
		e.putWord(b.buf[cs+ws:cs+2*ws], uint64(t.ChanDir()))

	case goir.TypeFunc:
		inCount := uint16(t.NumParams())
		outCount := uint16(t.NumResults())
		if t.IsVariadic() {
			outCount |= 1 << 15
		}
		binary.LittleEndian.PutUint16(b.buf[cs:cs+2], inCount)
		binary.LittleEndian.PutUint16(b.buf[cs+2:cs+4], outCount)
		pos := funcTypesOff
		for i := range t.NumParams() {
			pt := t.Param(i)
			b.putPtr(pos, e.typeSym(pt))
			e.enqueueType(pt)
			pos += ws
		}
		for i := range t.NumResults() {
			rt := t.Result(i)
			b.putPtr(pos, e.typeSym(rt))
			e.enqueueType(rt)
			pos += ws
		}

	case goir.TypeStruct:
		if pkgPath := structPkgPath(t); pkgPath != "" {
			b.putPtr(cs, e.emitABINameGlobal(sym+"$pkg", pkgPath, "", false, false))
		}
		if n := t.NumFields(); n > 0 && !e.shouldDropStructFields(t) {
			fieldsSym := e.emitStructFields(sym, t)
			b.putPtr(cs+ws, fieldsSym)
			e.putWord(b.buf[cs+2*ws:cs+3*ws], uint64(n))
			e.putWord(b.buf[cs+3*ws:cs+4*ws], uint64(n))
		}

	case goir.TypeInterface:
		if pkgPath := interfacePkgPath(t); pkgPath != "" {
			b.putPtr(cs, e.emitABINameGlobal(sym+"$pkg", pkgPath, "", false, false))
		}
		if n := t.NumMethods(); n > 0 {
			if e.useRel32RTTI() {
				e.writeInlineInterfaceMethods(t, b, imethodsOff)
				b.putPtrWithAddend(cs+ws, sym, imethodsOff)
			} else {
				imSym := e.emitInterfaceMethods(sym, t, b)
				b.putPtr(cs+ws, imSym)
			}
			e.putWord(b.buf[cs+2*ws:cs+3*ws], uint64(n))
			e.putWord(b.buf[cs+3*ws:cs+4*ws], uint64(n))
		}

	case goir.TypeMap:
		e.populateMapType(b, sym, t)
	}

	// Optional abi.UncommonType + [Mcount]abi.Method right after kind extension.
	if hasUncommon {
		e.writeUncommonMethods(b, t, goir.Type{}, declPkgPath, methods, uncommonOff, methodsOff, typeObservable)
	}
	b.writePtrToThis(ptrToThisSym)
	linkage := lir.LinkOnceODR
	if isWeakAuthoritative {
		// Authoritative declaring package for a method-bearing concrete type:
		// emit weak_odr so LLVM -O2 GlobalDCE cannot discard the descriptor
		// before cross-package linking while still deduplicating with downstream
		// linkonce_odr descriptors and dead-stripping unreferenced types at link time.
		linkage = lir.LinkWeakODR
	}
	b.finishWithLinkage(sym, linkage, e.symVis())
	return nil
}

func (e *emitter) writeUncommonMethods(b *typeDescBuilder, concreteT, synthPtrElem goir.Type, pkgPath string, methods []concreteMethod, uncommonOff, methodsOff int64, ownerVisible bool) {
	if pkgPath == "" && len(methods) > 0 && methods[0].pkgPath != "" {
		pkgPath = methods[0].pkgPath
	}
	if pkgPath != "" {
		b.writeNameOff(uncommonOff, pkgPath, "", "", false, false)
	}
	var xcount uint16
	for _, m := range methods {
		if isExportedName(m.name) {
			xcount++
		}
	}
	binary.LittleEndian.PutUint16(b.buf[uncommonOff+4:uncommonOff+6], uint16(len(methods)))
	binary.LittleEndian.PutUint16(b.buf[uncommonOff+6:uncommonOff+8], xcount)
	if len(methods) > 0 {
		binary.LittleEndian.PutUint32(b.buf[uncommonOff+8:uncommonOff+12], uint32(methodsOff-uncommonOff))
	}

	// Emit TypeOff/TextOff directly as 4-byte base-rel32 offsets when supported;
	// otherwise emit all pointer-sized indirect slots before 1-byte abi.Name
	// payloads so descriptor buffers incur zero inter-method alignment padding.
	useRel32 := e.useRel32RTTI()
	foreignOwner := e.opts.OpenWorldTypelinks && isForeignNonGenericMethodOwner(concreteT, e.pkg.PkgPath())
	for i, m := range methods {
		mOff := methodsOff + int64(i)*16
		exported := isExportedName(m.name)
		recordMtyp := !foreignOwner && exported &&
			(e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil || (!e.opts.PruneMethodTables && ownerVisible))
		if e.typelinkOwned != nil && !e.curEnqueueOwned {
			recordMtyp = false
		}
		var mtypSym string
		if m.sigNoRecv && m.sig != 0 && uint64(m.sig) < uint64(e.pkg.NumTypes()) {
			mt := e.pkg.Type(m.sig)
			mtypSym = e.typeSym(mt)
			e.enqueueType(mt)
		} else {
			mtypSym = e.ensureMethodMtypDescriptor(m.sig, recordMtyp)
		}
		var ifnSym, tfnSym string
		if e.isCallableUncommonMethod(m) {
			if m.promoted != nil {
				e.ensurePromotedMethodWrapper(m)
			}
			isIndirectPtr := (concreteT.Valid() && concreteT.Kind() == goir.TypePointer && !e.isDirectIface(concreteT)) ||
				(!concreteT.Valid() && synthPtrElem.Valid() && synthPtrElem.IsNotInHeap())
			if isIndirectPtr && !concreteT.Valid() {
				ifnSym = e.synthIndirectPtrMethodIfn(synthPtrElem, m)
			} else {
				ifnSym = e.methodIfaceCallSym(concreteT, m)
			}
			e.recordUncommonMethodSig(concreteT, m, ifnSym)
			tfnSym = m.sym
			if m.isValRecv && (!concreteT.Valid() || concreteT.Kind() == goir.TypePointer) {
				if isIndirectPtr {
					tfnSym = e.indirectPtrMethodTfn(concreteT, synthPtrElem, m, ifnSym)
				} else {
					tfnSym = ifnSym
				}
			}
			e.recordUncommonMethodSig(concreteT, m, tfnSym)
		}
		if useRel32 {
			b.putBaseRel32(mOff+4, mtypSym)
			b.putBaseRel32Func(mOff+8, ifnSym)
			b.putBaseRel32Func(mOff+12, tfnSym)
		} else {
			mtypOff := b.addIndirOff(mtypSym)
			ifnOff := b.addIndirFuncOff(ifnSym)
			tfnOff := b.addIndirFuncOff(tfnSym)
			binary.LittleEndian.PutUint32(b.buf[mOff+4:mOff+8], uint32(mtypOff))
			binary.LittleEndian.PutUint32(b.buf[mOff+8:mOff+12], uint32(ifnOff))
			binary.LittleEndian.PutUint32(b.buf[mOff+12:mOff+16], uint32(tfnOff))
		}
	}
	for i, m := range methods {
		mOff := methodsOff + int64(i)*16
		exported := isExportedName(m.name)
		var namePkg string
		if !exported && m.pkgPath != "" && m.pkgPath != pkgPath {
			namePkg = m.pkgPath
		}
		b.writeNameOff(mOff, m.name, "", namePkg, exported, false)
	}
}

func (e *emitter) shouldDropStructFields(t goir.Type) bool {
	if e.opts.DropStructFields == nil || !t.Valid() || t.Kind() != goir.TypeStruct || t.NumFields() == 0 {
		return false
	}
	// Restrict field-table pruning to named structs so purely body-local unnamed
	// structs can stay excluded from RawSummary.StructTypes / PlanKey without
	// risking cross-package LinkOnceODR descriptor mismatches.
	if t.Name() == "" {
		return false
	}
	// Preserve abi.StructType.Fields when hashing or comparing the struct can
	// panic (interface fields or composites containing them): stdlib
	// internal/runtime/maps.mapKeyError2 walks StructType.Fields on nil/empty
	// maps to reject unhashable dynamic keys (Go issue 23734).
	if algMayPanic(t) {
		return false
	}
	return e.opts.DropStructFields(e.typeDesc(t))
}

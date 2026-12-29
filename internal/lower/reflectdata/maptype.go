package reflectdata

import (
	"encoding/binary"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func needKeyUpdate(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeFloat32, goir.TypeFloat64, goir.TypeComplex64, goir.TypeComplex128, goir.TypeString, goir.TypeInterface:
		return true
	case goir.TypeArray, goir.TypeVector:
		return t.ArrayLen() > 0 && needKeyUpdate(t.Elem())
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" && needKeyUpdate(t.FieldType(i)) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

type mapGroupSpec struct {
	indirectKey   bool
	indirectElem  bool
	keysOff       int64
	slotSize      int64
	elemOffInSlot int64
	groupSize     int64
	groupAlign    int64
}

func computeMapGroupSpec(mapT goir.Type, wordSize, i64Align int64) mapGroupSpec {
	keyT, elemT := mapT.Key(), mapT.Elem()
	indirectKey := keyT.Size() > abiMapMaxKeyBytes || keyT.Align() > wordSize
	indirectElem := elemT.Size() > abiMapMaxElemBytes || elemT.Align() > wordSize

	storedKeySize, storedKeyAlign := keyT.Size(), max(keyT.Align(), 1)
	if indirectKey {
		storedKeySize, storedKeyAlign = wordSize, wordSize
	}
	storedElemSize, storedElemAlign := elemT.Size(), max(elemT.Align(), 1)
	if indirectElem {
		storedElemSize, storedElemAlign = wordSize, wordSize
	}

	// Interleaved slot struct: struct { key storedKey; elem storedElem }.
	elemOffInSlot := alignUp(storedKeySize, storedElemAlign)
	slotAlign := max(storedKeyAlign, storedElemAlign)
	rawSlotEnd := elemOffInSlot + storedElemSize
	if storedElemSize == 0 && elemOffInSlot > 0 {
		rawSlotEnd++
	}
	slotSize := alignUp(rawSlotEnd, slotAlign)

	// Group struct: struct { ctrl uint64; slots [8]slot }.
	keysOff := alignUp(8, slotAlign)
	groupAlign := max(i64Align, slotAlign)
	slotsTotal := abiMapGroupSlots * slotSize
	rawGroupEnd := keysOff + slotsTotal
	if slotsTotal == 0 {
		// Trailing zero-sized slots array after 8-byte ctrl reserves +1 byte
		// before alignment (matching cmd/compile/internal/reflectdata/map.go).
		rawGroupEnd++
	}
	groupSize := alignUp(rawGroupEnd, groupAlign)
	return mapGroupSpec{
		indirectKey:   indirectKey,
		indirectElem:  indirectElem,
		keysOff:       keysOff,
		slotSize:      slotSize,
		elemOffInSlot: elemOffInSlot,
		groupSize:     groupSize,
		groupAlign:    groupAlign,
	}
}

// MapGroupLayout computes the exact byte size, alignment, and indirect-storage
// flag of a single Go 1.24+ SwissMap 8-slot group (`struct { ctrl uint64; slots [8]slot }`),
// matching abi.MapType.GroupSize and emitMapGroupType.
func MapGroupLayout(mapT goir.Type, wordSize, i64Align int64) (groupSize, groupAlign int64, indirect bool) {
	if !mapT.Valid() || mapT.Kind() != goir.TypeMap {
		return 0, 1, false
	}
	gs := computeMapGroupSpec(mapT, wordSize, i64Align)
	return gs.groupSize, gs.groupAlign, gs.indirectKey || gs.indirectElem
}

// MapGroupTypeSymbol returns the canonical RTTI global symbol emitted by
// populateMapType for a SwissMap's 8-slot group descriptor.
func MapGroupTypeSymbol(pkgPath string, mapT goir.Type) string {
	return TypeSymbol(pkgPath, mapT) + "$group"
}

func (e *emitter) populateMapType(b *typeDescBuilder, mapSym string, t goir.Type) {
	ws, cs := e.wordSize, e.abiTypeSize
	keyT, elemT := t.Key(), t.Elem()
	gs := computeMapGroupSpec(t, ws, e.i64Align)

	groupSym := e.emitMapGroupType(
		mapSym+"$group", keyT, elemT,
		gs.indirectKey, gs.indirectElem,
		gs.keysOff, gs.slotSize, gs.elemOffInSlot, gs.groupSize, gs.groupAlign,
	)

	var hashValSym string
	if isComparable(keyT) {
		hashValSym = e.ensureHashFuncVal(keyT)
	}

	var flags uint32
	if needKeyUpdate(keyT) {
		flags |= abiMapNeedKeyUpdate
	}
	if algMayPanic(keyT) {
		flags |= abiMapHashMightPanic
	}
	if gs.indirectKey {
		flags |= abiMapIndirectKey
	}
	if gs.indirectElem {
		flags |= abiMapIndirectElem
	}

	b.putPtr(cs+0*ws, e.typeSym(keyT))
	b.putPtr(cs+1*ws, e.typeSym(elemT))
	e.enqueueType(keyT)
	e.enqueueType(elemT)
	b.putPtr(cs+2*ws, groupSym)
	b.putPtr(cs+3*ws, hashValSym)
	e.putWord(b.buf[cs+4*ws:cs+5*ws], uint64(gs.groupSize))
	if e.goMinor >= 27 {
		e.putWord(b.buf[cs+5*ws:cs+6*ws], uint64(gs.keysOff))
		e.putWord(b.buf[cs+6*ws:cs+7*ws], uint64(gs.slotSize))
		e.putWord(b.buf[cs+7*ws:cs+8*ws], uint64(gs.keysOff+gs.elemOffInSlot))
		e.putWord(b.buf[cs+8*ws:cs+9*ws], uint64(gs.slotSize))
		e.putWord(b.buf[cs+9*ws:cs+10*ws], uint64(gs.elemOffInSlot))
		binary.LittleEndian.PutUint32(b.buf[cs+10*ws:cs+10*ws+4], flags)
	} else {
		e.putWord(b.buf[cs+5*ws:cs+6*ws], uint64(gs.slotSize))
		e.putWord(b.buf[cs+6*ws:cs+7*ws], uint64(gs.elemOffInSlot))
		binary.LittleEndian.PutUint32(b.buf[cs+7*ws:cs+7*ws+4], flags)
	}
}

func (e *emitter) emitMapGroupType(
	groupSym string,
	keyT, elemT goir.Type,
	indirectKey, indirectElem bool,
	keysOff, slotSize, elemOffInSlot, groupSize, groupAlign int64,
) string {
	if e.seenGlobals[groupSym] {
		return groupSym
	}
	ws := e.wordSize
	var groupPtrBytes int64
	for i := range abiMapGroupSlots {
		kOff := keysOff + i*slotSize
		eOff := kOff + elemOffInSlot
		if indirectKey {
			groupPtrBytes = max(groupPtrBytes, kOff+ws)
		} else if kp := e.ptrBytes(keyT); kp > 0 {
			groupPtrBytes = max(groupPtrBytes, kOff+kp)
		}
		if indirectElem {
			groupPtrBytes = max(groupPtrBytes, eOff+ws)
		} else if ep := e.ptrBytes(elemT); ep > 0 {
			groupPtrBytes = max(groupPtrBytes, eOff+ep)
		}
	}

	var gcDataSym string
	if groupPtrBytes > 0 {
		nBytes := max(((groupPtrBytes+ws-1)/ws+7)/8, 1)
		bitmap := make([]byte, nBytes)
		setWord := func(off int64) {
			if w := off / ws; w >= 0 && int(w/8) < len(bitmap) {
				bitmap[w/8] |= 1 << (w % 8)
			}
		}
		for i := range abiMapGroupSlots {
			kOff := keysOff + i*slotSize
			eOff := kOff + elemOffInSlot
			if indirectKey {
				setWord(kOff)
			} else {
				e.markGCBitmap(keyT, kOff, bitmap)
			}
			if indirectElem {
				setWord(eOff)
			} else {
				e.markGCBitmap(elemT, eOff, bitmap)
			}
		}
		gcDataSym = e.internGCData(bitmap)
	}

	groupDesc := "group[" + e.typeDesc(keyT) + "]" + e.typeDesc(elemT)
	groupName := "map.group[" + formatGoTypeString(keyT, e.pkgNames, nil) + "]" + formatGoTypeString(elemT, e.pkgNames, nil)
	b := newTypeDescBuilder(e, e.kindDescriptorSize(goir.TypeStruct))
	align := uint8(max(groupAlign, 1))
	b.writeABITypeHeader(
		groupSize, groupPtrBytes, typeHash32(groupDesc),
		0, align, align, goirToABIKind[goir.TypeStruct],
		"", gcDataSym, groupName, false,
	)
	b.finish(groupSym, lir.VisHidden)
	return groupSym
}

func (e *emitter) emitSyntheticSliceType(elem goir.Type, recordTypelink bool) string {
	desc := "[]" + e.typeDesc(elem)
	sym := "rtti.type." + keyFromHintDesc(goir.TypeSlice.String(), desc)
	strText := "[]" + formatGoTypeString(elem, e.pkgNames, nil)
	if e.seenGlobals[sym] {
		if recordTypelink && !e.opts.SkipTypelinks {
			e.recordEmittedTypeSym(sym, strText)
		}
		return sym
	}
	ws, cs := e.wordSize, e.abiTypeSize
	gcSym := e.internGCData([]byte{1})
	b := newTypeDescBuilder(e, e.kindDescriptorSize(goir.TypeSlice))
	b.writeABITypeHeader(
		3*ws, ws, typeHash32(desc),
		0, uint8(ws), uint8(ws), goirToABIKind[goir.TypeSlice],
		"", gcSym, strText, false,
	)
	b.putPtr(cs, e.typeSym(elem))
	b.finish(sym, e.symVis())
	if recordTypelink && !e.opts.SkipTypelinks {
		e.recordEmittedTypeSym(sym, strText)
	}
	return sym
}

// maybeEmitSyntheticPtrType synthesizes a *T descriptor when *T is absent from
// pkg's GoIR types but promoted value-receiver methods exist on *T, returning
// the PtrToThis symbol only when t should link to it.
func (e *emitter) maybeEmitSyntheticPtrType(t goir.Type, methods []concreteMethod, typeObservable, isDeclPkg, isAuthoritativeMethods bool) string {
	wantPtrToThis := typeObservable && (isAuthoritativeMethods || !e.opts.PruneMethodTables || e.opts.KeepMethodMetadata)
	wantWeakPtr := e.opts.KeepAuthoritativeMethodTypes && e.pkg.PkgPath() != "runtime" && isDeclPkg
	if !wantPtrToThis && !wantWeakPtr {
		return ""
	}
	var ptrMethods []concreteMethod
	if mk := typeMethodSetKey(t); mk != "" {
		ptrMethods = e.methodsByTy["*"+mk]
	} else if len(methods) > 0 {
		ptrMethods = methods
	}
	if len(ptrMethods) == 0 {
		return ""
	}
	emitMethods := ptrMethods
	if !wantPtrToThis && e.opts.PruneMethodTables && !e.opts.KeepMethodMetadata {
		emitMethods = nil
		for _, m := range ptrMethods {
			if e.isLiveConcreteMethod(m) {
				emitMethods = append(emitMethods, m)
			}
		}
		if len(emitMethods) == 0 {
			return ""
		}
	} else if e.opts.PruneMethodTables && e.opts.KeepMethodMetadata {
		emitMethods = nil
		for _, m := range ptrMethods {
			if isExportedName(m.name) || e.isLiveConcreteMethod(m) {
				emitMethods = append(emitMethods, m)
			}
		}
		if len(emitMethods) == 0 {
			return ""
		}
	}
	ptrLinkage := lir.LinkOnceODR
	if isAuthoritativeMethods || wantWeakPtr {
		ptrLinkage = lir.LinkWeakODR
	}
	synSym := e.emitSyntheticPtrTypeWithMethods(t, emitMethods, ptrLinkage)
	if wantPtrToThis {
		return synSym
	}
	return ""
}

// emitSyntheticPtrTypeWithMethods synthesizes an authoritative *T descriptor
// for a named value type T that has value-receiver methods even when *T did
// not appear in T's defining package's GoIR types, so cross-package
// reflect.TypeOf(&T{}).NumMethod() / reflect.PointerTo(reflect.TypeOf(T{}))
// observe T's promoted value-receiver method table.
func (e *emitter) emitSyntheticPtrTypeWithMethods(elem goir.Type, methods []concreteMethod, linkage lir.Linkage) string {
	desc := "*" + e.typeDesc(elem)
	sym := "rtti.type." + keyFromHintDesc(goir.TypePointer.String(), desc)
	if e.seenGlobals[sym] {
		return sym
	}
	if _, exists := e.symCanonical[sym]; exists {
		return sym
	}
	e.symCanonical[sym] = desc

	ws, cs := e.wordSize, e.abiTypeSize
	gcSym := e.internGCData([]byte{1})
	kindEnd := e.kindDescriptorSize(goir.TypePointer)
	uncommonOff := kindEnd
	methodsOff := uncommonOff + 16
	fixedEnd := methodsOff + int64(len(methods))*16

	var tflag uint8 = tflagRegularMemory | tflagUncommon
	kind := goirToABIKind[goir.TypePointer]
	if e.goMinor >= 26 {
		tflag |= tflagDirectIface
	} else {
		kind |= abiKindDirectIface
	}

	strText := "*" + formatGoTypeString(elem, e.pkgNames, nil)
	b := newTypeDescBuilder(e, fixedEnd)
	b.writeABITypeHeader(
		ws, ws, typeHash32(desc),
		tflag, uint8(ws), uint8(ws), kind,
		e.ensureRegularMemEqFuncVal(ws), gcSym, strText, isTypeNameExported(elem),
	)
	b.putPtr(cs, e.typeSym(elem))
	ownerVisible := e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(elem)
	e.writeUncommonMethods(b, goir.Type{}, typeDeclPkgPath(elem), methods, uncommonOff, methodsOff, ownerVisible)
	b.finishWithLinkage(sym, linkage, e.symVis())
	e.recordSyntheticElemTypelink(elem, sym, strText)
	return sym
}

// ensureMethodMtypDescriptor returns the RTTI symbol for the receiverless
// abi.FuncType of method signature sigID (dropping Param(0)), synthesizing a
// LinkOnceODR descriptor if that exact receiverless FuncType is not in pkg.
func (e *emitter) ensureMethodMtypDescriptor(sigID goir.TypeID, recordTypelink bool) string {
	if sigID == 0 || uint64(sigID) >= uint64(e.pkg.NumTypes()) {
		return ""
	}
	fnSig := e.pkg.Type(sigID)
	if !fnSig.Valid() || fnSig.Kind() != goir.TypeFunc {
		return ""
	}
	if fnSig.NumParams() == 0 {
		sym := e.typeSym(fnSig)
		e.enqueueType(fnSig)
		if recordTypelink && !e.opts.SkipTypelinks && !fnSig.CallConv().IsNative() {
			e.recordEmittedTypeSym(sym, formatGoTypeString(fnSig, e.pkgNames, nil))
		}
		return sym
	}
	params := make([]goir.Type, fnSig.NumParams()-1)
	for i := range params {
		params[i] = fnSig.Param(i + 1)
	}
	results := make([]goir.Type, fnSig.NumResults())
	for i := range results {
		results[i] = fnSig.Result(i)
	}
	desc := encodeCanonicalFuncParts(params, results, fnSig.IsVariadic(), fnSig.CallConv(), nil)
	if existing, ok := e.unnamedFuncByDesc[desc]; ok {
		sym := e.typeSym(existing)
		e.enqueueType(existing)
		if recordTypelink && !e.opts.SkipTypelinks && !fnSig.CallConv().IsNative() {
			e.recordEmittedTypeSym(sym, formatGoTypeString(existing, e.pkgNames, nil))
		}
		return sym
	}
	sym := "rtti.type." + keyFromHintDesc(goir.TypeFunc.String(), desc)
	strText := formatGoFuncString(params, results, fnSig.IsVariadic(), e.pkgNames, nil)
	isNative := fnSig.CallConv().IsNative()
	if e.seenGlobals[sym] {
		if recordTypelink && !e.opts.SkipTypelinks && !isNative {
			e.recordEmittedTypeSym(sym, strText)
		}
		return sym
	}
	if _, exists := e.symCanonical[sym]; exists {
		if recordTypelink && !e.opts.SkipTypelinks && !isNative {
			e.recordEmittedTypeSym(sym, strText)
		}
		return sym
	}
	e.symCanonical[sym] = desc

	ws, cs := e.wordSize, e.abiTypeSize
	var size, ptrData int64
	var gcSym string
	if isNative {
		size, ptrData = e.addrSize, 0
	} else {
		size, ptrData = ws, ws
		gcSym = e.internGCData([]byte{1})
	}
	var tflag uint8
	kind := goirToABIKind[goir.TypeFunc]
	if !isNative {
		if e.goMinor >= 26 {
			tflag |= tflagDirectIface
		} else {
			kind |= abiKindDirectIface
		}
	}

	kindEnd := e.kindDescriptorSize(goir.TypeFunc)
	fixedEnd := kindEnd + int64(len(params)+len(results))*ws
	b := newTypeDescBuilder(e, fixedEnd)
	b.writeABITypeHeader(
		size, ptrData, typeHash32(desc),
		tflag, uint8(size), uint8(size), kind,
		"", gcSym, strText, false,
	)
	inCount := uint16(len(params))
	outCount := uint16(len(results))
	if fnSig.IsVariadic() {
		outCount |= 1 << 15
	}
	binary.LittleEndian.PutUint16(b.buf[cs:cs+2], inCount)
	binary.LittleEndian.PutUint16(b.buf[cs+2:cs+4], outCount)
	pos := kindEnd
	for _, pt := range params {
		b.putPtr(pos, e.typeSym(pt))
		e.enqueueType(pt)
		pos += ws
	}
	for _, rt := range results {
		b.putPtr(pos, e.typeSym(rt))
		e.enqueueType(rt)
		pos += ws
	}
	b.finish(sym, e.symVis())
	if !isNative && recordTypelink && !e.opts.SkipTypelinks {
		e.recordEmittedTypeSym(sym, strText)
	}
	return sym
}

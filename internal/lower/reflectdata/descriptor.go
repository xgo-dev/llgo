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

type typeDescBuilder struct {
	e        *emitter
	buf      []byte
	relocs   []lir.Reloc
	ptrSlots map[string]int32
	nameOffs map[string]int32
}

func newTypeDescBuilder(e *emitter, fixedSize int64) *typeDescBuilder {
	return &typeDescBuilder{
		e:        e,
		buf:      make([]byte, fixedSize),
		ptrSlots: make(map[string]int32),
		nameOffs: make(map[string]int32),
	}
}

func (b *typeDescBuilder) putPtr(off int64, sym string) {
	if sym == "" {
		return
	}
	b.relocs = append(b.relocs, lir.Reloc{Offset: off, Sym: sym, Kind: lir.RelocAbsPtr})
}

func (b *typeDescBuilder) addIndirOff(sym string) int32 {
	return b.addIndirOffKind(sym, lir.RelocAbsPtr)
}

func (b *typeDescBuilder) addIndirFuncOff(sym string) int32 {
	return b.addIndirOffKind(sym, lir.RelocAbsFuncPtr)
}

func (b *typeDescBuilder) addIndirOffKind(sym string, kind uint8) int32 {
	if sym == "" {
		return 0
	}
	if off, ok := b.ptrSlots[sym]; ok {
		return off
	}
	ws := b.e.wordSize
	aligned := alignUp(int64(len(b.buf)), ws)
	if aligned > int64(len(b.buf)) {
		b.buf = append(b.buf, make([]byte, aligned-int64(len(b.buf)))...)
	}
	slotOff := int64(len(b.buf))
	b.buf = append(b.buf, make([]byte, ws)...)
	b.relocs = append(b.relocs, lir.Reloc{Offset: slotOff, Sym: sym, Kind: kind})
	off := reflectOffIndirTag | int32(slotOff)
	b.ptrSlots[sym] = off
	return off
}

func (b *typeDescBuilder) addNameOff(name, tag string, exported, embedded bool) int32 {
	return b.addNameOffWithPkg(name, tag, "", exported, embedded)
}

func (b *typeDescBuilder) addNameOffWithPkg(name, tag, pkgPath string, exported, embedded bool) int32 {
	raw := encodeABINameWithPkg(name, tag, pkgPath, exported, embedded)
	key := string(raw)
	if off, ok := b.nameOffs[key]; ok {
		return off
	}
	off := int32(len(b.buf))
	b.buf = append(b.buf, raw...)
	b.nameOffs[key] = off
	return off
}

func (b *typeDescBuilder) writeABITypeHeader(
	size, ptrData int64,
	hash uint32,
	tflag, align, fieldAlign, kind uint8,
	eqValSym, gcDataSym, strName string,
	strExported bool,
) {
	ws := b.e.wordSize
	b.e.putWord(b.buf[0:ws], uint64(size))
	b.e.putWord(b.buf[ws:2*ws], uint64(ptrData))
	binary.LittleEndian.PutUint32(b.buf[2*ws:2*ws+4], hash)
	b.buf[2*ws+4] = tflag
	b.buf[2*ws+5] = align
	b.buf[2*ws+6] = fieldAlign
	b.buf[2*ws+7] = kind
	b.putPtr(2*ws+8, eqValSym)
	b.putPtr(3*ws+8, gcDataSym)
	strOff := b.addNameOff(strName, "", strExported, false)
	binary.LittleEndian.PutUint32(b.buf[4*ws+8:4*ws+12], uint32(strOff))
}

// writePtrToThis appends the optional PtrToThis indirection slot AFTER all
// kind-specific embedded payloads (such as InterfaceType $imethods names/types
// and UncommonType methods) so LinkOnceODR cross-package deduplication never
// shifts offsets referenced by separate $imethods globals.
func (b *typeDescBuilder) writePtrToThis(ptrToThisSym string) {
	if ptrToThisSym == "" {
		return
	}
	ws := b.e.wordSize
	ptrOff := b.addIndirOff(ptrToThisSym)
	binary.LittleEndian.PutUint32(b.buf[4*ws+12:4*ws+16], uint32(ptrOff))
}

func (b *typeDescBuilder) finish(sym string, vis lir.Visibility) {
	b.finishWithLinkage(sym, lir.LinkOnceODR, vis)
}

func (b *typeDescBuilder) finishWithLinkage(sym string, linkage lir.Linkage, vis lir.Visibility) {
	ws := b.e.wordSize
	if aligned := alignUp(int64(len(b.buf)), ws); aligned > int64(len(b.buf)) {
		b.buf = append(b.buf, make([]byte, aligned-int64(len(b.buf)))...)
	}
	b.e.addGlobalIfNew(lir.Global{
		Sym:     sym,
		TypeID:  b.e.cgu.AddArrayType(b.e.i8T, int64(len(b.buf))),
		Linkage: linkage,
		Vis:     vis,
		Const:   true,
		Align:   int32(ws),
		Data:    b.buf,
		Relocs:  b.relocs,
	})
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

// isTypeReflectObservable reports whether t's descriptor metadata (concrete
// methods, PtrToThis, ArrayType.Slice) can be observed by reflect under
// closed-world typelinks mode. When SkipTypelinks is true, SliceHash does not
// key on TypelinkVisible, so this conservatively returns true for cache soundness.
func (e *emitter) isTypeReflectObservable(t goir.Type) bool {
	if e.opts.SkipTypelinks || e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil {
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

	// Compiler-synthesized coroutine defer state/node structs are only passed to
	// runtime.gcAlloc for GC bitmap scanning (never compared, hashed, or
	// observed by reflect): emit a minimal GC-only descriptor with zero eq/hash,
	// zero $fields, and zero typelinks overhead.
	if isInternalCoroAuxType(t) {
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
		_ = e.ensureHashFuncVal(t)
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

	typeObservable := e.isTypeReflectObservable(t)
	keepMethods := typeObservable || (t.Name() == "" && t.Kind() != goir.TypePointer && !e.shouldDropStructFields(t))
	var methods []concreteMethod
	if t.Kind() != goir.TypeInterface && keepMethods {
		if !e.opts.PruneMethodTables {
			if ms := e.concreteMethodsFor(t); len(ms) > 0 {
				methods = ms
			}
		} else if e.opts.KeepMethodMetadata {
			// Under Level 1 (PruneMethodTables + KeepMethodMetadata), reflect
			// only observes exported methods on concrete types (ExportedMethods)
			// and live interface methods (Implements/assertions in LiveMethodNames).
			if ms := e.concreteMethodsFor(t); len(ms) > 0 {
				for _, m := range ms {
					if isExportedName(m.name) || e.isLiveConcreteMethod(m) {
						methods = append(methods, m)
					}
				}
			}
		} else if len(e.opts.LiveMethodNames) > 0 {
			if ms := e.concreteMethodsFor(t); len(ms) > 0 {
				for _, m := range ms {
					if e.isLiveConcreteMethod(m) {
						methods = append(methods, m)
					}
				}
			}
		}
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

	isDeclPkg := declPkgPath != "" && declPkgPath == e.pkg.PkgPath()
	isAuthoritativeMethods := typeObservable && e.opts.KeepMethodMetadata && e.pkg.PkgPath() != "runtime" &&
		len(methods) > 0 && isDeclPkg
	var ptrToThisSym string
	ptrHasMethods := false
	if pt, ok := e.ptrToType[e.typeDesc(t)]; ok {
		ptrHasMethods = len(e.concreteMethodsFor(pt)) > 0
		if e.opts.SkipTypelinks || e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil ||
			e.isLeafOrSummaryVisible(pt) ||
			(ptrHasMethods && e.isLeafOrSummaryVisible(t)) {
			ptrToThisSym = e.typeSym(pt)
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

	case goir.TypeSlice:
		b.putPtr(cs, e.typeSym(t.Elem()))

	case goir.TypeArray:
		elem := t.Elem()
		b.putPtr(cs, e.typeSym(elem))
		arrTypelink := e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(t)
		var sliceSym string
		if st, ok := e.sliceToElem[e.typeDesc(elem)]; ok {
			sliceSym = e.typeSym(st)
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
			b.putPtr(pos, e.typeSym(t.Param(i)))
			pos += ws
		}
		for i := range t.NumResults() {
			b.putPtr(pos, e.typeSym(t.Result(i)))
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
			imSym := e.emitInterfaceMethods(sym, t, b)
			b.putPtr(cs+ws, imSym)
			e.putWord(b.buf[cs+2*ws:cs+3*ws], uint64(n))
			e.putWord(b.buf[cs+3*ws:cs+4*ws], uint64(n))
		}

	case goir.TypeMap:
		e.populateMapType(b, sym, t)
	}

	// Optional abi.UncommonType + [Mcount]abi.Method right after kind extension.
	if hasUncommon {
		e.writeUncommonMethods(b, t, declPkgPath, methods, uncommonOff, methodsOff, typeObservable)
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

func (e *emitter) writeUncommonMethods(b *typeDescBuilder, concreteT goir.Type, pkgPath string, methods []concreteMethod, uncommonOff, methodsOff int64, ownerVisible bool) {
	if pkgPath == "" && len(methods) > 0 && methods[0].pkgPath != "" {
		pkgPath = methods[0].pkgPath
	}
	if pkgPath != "" {
		pkgOff := b.addNameOff(pkgPath, "", false, false)
		binary.LittleEndian.PutUint32(b.buf[uncommonOff:uncommonOff+4], uint32(pkgOff))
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

	// Emit all 8-byte aligned pointer indirection slots before 1-byte abi.Name
	// payloads so descriptor buffers incur zero inter-method alignment padding.
	for i, m := range methods {
		mOff := methodsOff + int64(i)*16
		exported := isExportedName(m.name)
		recordMtyp := e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil ||
			(!e.opts.PruneMethodTables && ownerVisible && exported)
		var mtypSym string
		if m.sigNoRecv && m.sig != 0 && uint64(m.sig) < uint64(e.pkg.NumTypes()) {
			mtypSym = e.typeSym(e.pkg.Type(m.sig))
		} else {
			mtypSym = e.ensureMethodMtypDescriptor(m.sig, recordMtyp)
		}
		mtypOff := b.addIndirOff(mtypSym)
		var ifnOff, tfnOff int32
		if e.isCallableUncommonMethod(m) {
			if m.promoted != nil {
				e.ensurePromotedMethodWrapper(m)
			}
			ifnSym := e.methodIfaceCallSym(concreteT, m)
			e.recordUncommonMethodSig(concreteT, m, ifnSym)
			ifnOff = b.addIndirFuncOff(ifnSym)
			tfnSym := m.sym
			if m.isValRecv && (!concreteT.Valid() || concreteT.Kind() == goir.TypePointer) {
				tfnSym = ifnSym
			}
			e.recordUncommonMethodSig(concreteT, m, tfnSym)
			tfnOff = b.addIndirFuncOff(tfnSym)
		}
		binary.LittleEndian.PutUint32(b.buf[mOff+4:mOff+8], uint32(mtypOff))
		binary.LittleEndian.PutUint32(b.buf[mOff+8:mOff+12], uint32(ifnOff))
		binary.LittleEndian.PutUint32(b.buf[mOff+12:mOff+16], uint32(tfnOff))
	}
	for i, m := range methods {
		mOff := methodsOff + int64(i)*16
		exported := isExportedName(m.name)
		var namePkg string
		if !exported && m.pkgPath != "" && m.pkgPath != pkgPath {
			namePkg = m.pkgPath
		}
		nameOff := b.addNameOffWithPkg(m.name, "", namePkg, exported, false)
		binary.LittleEndian.PutUint32(b.buf[mOff:mOff+4], uint32(nameOff))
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

func (e *emitter) emitStructFields(typeSym string, t goir.Type) string {
	n := t.NumFields()
	if n == 0 {
		return ""
	}
	fieldsSym := typeSym + "$fields"
	if e.seenGlobals[fieldsSym] {
		return fieldsSym
	}
	ws := e.wordSize
	data := make([]byte, int64(n)*e.fieldEntrySz)
	relocs := make([]lir.Reloc, 0, n*2)
	for i := range n {
		f, base := t.Field(i), int64(i)*e.fieldEntrySz
		nameSym := e.emitABINameGlobal(
			fmt.Sprintf("%s$f%d", typeSym, i),
			f.Name, f.Tag, isExportedName(f.Name), f.Embedded,
		)
		relocs = append(relocs,
			lir.Reloc{Offset: base, Sym: nameSym, Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: base + ws, Sym: e.typeSym(t.FieldType(i)), Kind: lir.RelocAbsPtr},
		)
		e.putWord(data[base+2*ws:base+3*ws], uint64(f.Offset))
	}
	e.addGlobalIfNew(lir.Global{
		Sym: fieldsSym, TypeID: e.cgu.AddArrayType(e.fieldEntryT, int64(n)),
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return fieldsSym
}

func (e *emitter) emitInterfaceMethods(typeSym string, t goir.Type, b *typeDescBuilder) string {
	n := t.NumMethods()
	if n == 0 {
		return ""
	}
	imSym := typeSym + "$imethods"
	if e.seenGlobals[imSym] {
		return imSym
	}
	ifacePkg := interfacePkgPath(t)
	data := make([]byte, int64(n)*e.imethodSz)
	for i := range n {
		base := int64(i) * e.imethodSz
		typOff := b.addIndirOff(e.typeSym(t.MethodSig(i)))
		binary.LittleEndian.PutUint32(data[base+4:base+8], uint32(typOff))
	}
	for i := range n {
		m := t.Method(i)
		base := int64(i) * e.imethodSz
		exported := isExportedName(m.Name)
		var namePkg string
		if !exported && m.PkgPath != "" && m.PkgPath != ifacePkg {
			namePkg = m.PkgPath
		}
		nameOff := b.addNameOffWithPkg(m.Name, "", namePkg, exported, false)
		binary.LittleEndian.PutUint32(data[base:base+4], uint32(nameOff))
	}
	e.addGlobalIfNew(lir.Global{
		Sym: imSym, TypeID: e.cgu.AddArrayType(e.imethodT, int64(n)),
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: 4, Data: data,
	})
	return imSym
}

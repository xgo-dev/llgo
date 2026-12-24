package reflectdata

import (
	"encoding/binary"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) abiKind(t goir.Type) uint8 {
	var k uint8
	if int(t.Kind()) < len(goirToABIKind) {
		k = goirToABIKind[t.Kind()]
	}
	if e.isDirectIface(t) {
		k |= abiKindDirectIface
	}
	return k
}

func (e *emitter) isDirectIface(t goir.Type) bool {
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan:
		return true
	case goir.TypeFunc:
		return !t.IsNativeFunc()
	case goir.TypeArray:
		return t.ArrayLen() == 1 && e.isDirectIface(t.Elem())
	case goir.TypeStruct:
		return t.NumFields() == 1 && e.isDirectIface(t.FieldType(0))
	default:
		return false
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
	if !t.Valid() || !t.HasPointers() {
		return
	}
	setWord := func(off int64) {
		if w := off / e.wordSize; w >= 0 && int(w/8) < len(bits) {
			bits[w/8] |= 1 << (w % 8)
		}
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan, goir.TypeString, goir.TypeSlice:
		setWord(baseOff)
	case goir.TypeFunc:
		if !t.IsNativeFunc() {
			setWord(baseOff)
		}
	case goir.TypeInterface:
		setWord(baseOff)
		setWord(baseOff + e.wordSize)
	case goir.TypeArray:
		if elem := t.Elem(); elem.HasPointers() {
			for i := range t.ArrayLen() {
				e.markGCBitmap(elem, baseOff+i*elem.Size(), bits)
			}
		}
	case goir.TypeStruct:
		for i := range t.NumFields() {
			e.markGCBitmap(t.FieldType(i), baseOff+t.Field(i).Offset, bits)
		}
	}
}

func isComparable(t goir.Type) bool {
	if !isDataType(t) {
		return false
	}
	switch t.Kind() {
	case goir.TypeSlice, goir.TypeMap, goir.TypeFunc:
		return false
	case goir.TypeArray, goir.TypeVector:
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

func (e *emitter) emitTypeDescriptor(t goir.Type) error {
	e.ensureTypes()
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

	ws := e.wordSize
	nameText := t.Name()
	if nameText == "" {
		nameText = desc
	}
	nameSym := e.emitCString(sym+"$name", nameText)
	ptrData := e.ptrBytes(t)

	var gcDataSym string
	if ptrData > 0 {
		nBytes := max(((ptrData+ws-1)/ws+7)/8, 1)
		bitmap := make([]byte, nBytes)
		e.markGCBitmap(t, 0, bitmap)
		gcDataSym = sym + "$gcdata"
		e.addGlobalIfNew(lir.Global{
			Sym: gcDataSym, TypeID: e.cgu.AddArrayType(e.i8T, int64(len(bitmap))),
			Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: 1, Data: bitmap,
		})
	}

	var eqSym, hashSym string
	if isComparable(t) && (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Kind() == goir.TypeVector || t.Name() != "") {
		eqSym = e.emitFuncVal(e.synthesizeEq(t))
		hashSym = e.emitFuncVal(e.synthesizeHash(t))
	}

	tflag := tflagExtraStar
	if t.Name() != "" {
		tflag |= tflagNamed
	}
	if isRegularMemory(t) {
		tflag |= tflagRegularMemory
	}

	var fieldsSym, methodsSym string
	var methodCount, fieldCount uint32
	if t.Kind() == goir.TypeStruct {
		fieldCount = uint32(t.NumFields())
		fieldsSym = e.emitStructFields(sym, t)
	}
	if t.Kind() == goir.TypeInterface {
		methodCount = uint32(t.NumMethods())
		methodsSym = e.emitInterfaceMethods(sym, t)
	} else if !e.opts.PruneMethodTables {
		if mk := typeMethodSetKey(t); mk != "" {
			if methods := e.methodsByTy[mk]; len(methods) > 0 {
				tflag |= tflagUncommon
				methodCount = uint32(len(methods))
				methodsSym = e.emitConcreteMethodTable(sym, methods)
			}
		}
	}

	hdrType := e.rttiHdrT
	dataSize := e.rttiHdrSize
	if t.Kind() == goir.TypeMap {
		hdrType = e.mapRttiT
		dataSize = e.mapRttiSize
	}
	data := make([]byte, dataSize)
	e.putWord(data[0:ws], uint64(t.Size()))
	e.putWord(data[ws:2*ws], uint64(ptrData))
	binary.LittleEndian.PutUint32(data[2*ws:2*ws+4], typeHash32(desc))
	data[2*ws+4] = tflag
	data[2*ws+5] = uint8(max(t.Align(), 1))
	data[2*ws+6] = uint8(max(t.Align(), 1))
	data[2*ws+7] = e.abiKind(t)
	binary.LittleEndian.PutUint32(data[8*ws+8:8*ws+12], methodCount)
	binary.LittleEndian.PutUint32(data[8*ws+12:8*ws+16], fieldCount)

	var relocs []lir.Reloc
	for i, targetSym := range []string{eqSym, hashSym, gcDataSym, nameSym, fieldsSym, methodsSym} {
		if targetSym != "" {
			relocs = append(relocs, lir.Reloc{Offset: int64(2+i)*ws + 8, Sym: targetSym, Kind: lir.RelocAbsPtr})
		}
	}
	if t.Kind() == goir.TypeMap {
		if kt := t.Key(); kt.Valid() && isDataType(kt) {
			relocs = append(relocs, lir.Reloc{Offset: e.rttiHdrSize, Sym: e.typeSym(kt), Kind: lir.RelocAbsPtr})
		}
		if et := t.Elem(); et.Valid() && isDataType(et) {
			relocs = append(relocs, lir.Reloc{Offset: e.rttiHdrSize + ws, Sym: e.typeSym(et), Kind: lir.RelocAbsPtr})
		}
	}
	e.addGlobalIfNew(lir.Global{
		Sym: sym, TypeID: hdrType, Linkage: lir.LinkOnceODR,
		Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return nil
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
		relocs = append(relocs,
			lir.Reloc{Offset: base, Sym: e.emitCString(fmt.Sprintf("%s$f%d", typeSym, i), f.Name), Kind: lir.RelocAbsPtr},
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

func (e *emitter) emitConcreteMethodTable(typeSym string, methods []concreteMethod) string {
	n := len(methods)
	if n == 0 {
		return ""
	}
	mSym := typeSym + "$methods"
	if e.seenGlobals[mSym] {
		return mSym
	}
	ws := e.wordSize
	data := make([]byte, int64(n)*e.methodEntrySz)
	relocs := make([]lir.Reloc, 0, n*3)
	for i, m := range methods {
		base := int64(i) * e.methodEntrySz
		relocs = append(relocs, lir.Reloc{Offset: base, Sym: e.emitCString(fmt.Sprintf("%s$m%d", typeSym, i), m.name), Kind: lir.RelocAbsPtr})
		if m.sig != 0 && uint64(m.sig) < uint64(e.pkg.NumTypes()) {
			relocs = append(relocs, lir.Reloc{Offset: base + ws, Sym: e.typeSym(e.pkg.Type(m.sig)), Kind: lir.RelocAbsPtr})
		}
		relocs = append(relocs, lir.Reloc{Offset: base + 2*ws, Sym: m.sym, Kind: lir.RelocAbsPtr})
	}
	e.addGlobalIfNew(lir.Global{
		Sym: mSym, TypeID: e.cgu.AddArrayType(e.methodEntryT, int64(n)),
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return mSym
}

func (e *emitter) emitInterfaceMethods(typeSym string, t goir.Type) string {
	n := t.NumMethods()
	if n == 0 {
		return ""
	}
	imSym := typeSym + "$imethods"
	if e.seenGlobals[imSym] {
		return imSym
	}
	ws := e.wordSize
	data := make([]byte, int64(n)*e.imethodSz)
	relocs := make([]lir.Reloc, 0, n*2)
	for i := range n {
		base := int64(i) * e.imethodSz
		relocs = append(relocs,
			lir.Reloc{Offset: base, Sym: e.emitCString(fmt.Sprintf("%s$im%d", typeSym, i), t.Method(i).Name), Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: base + ws, Sym: e.typeSym(t.MethodSig(i)), Kind: lir.RelocAbsPtr},
		)
	}
	e.addGlobalIfNew(lir.Global{
		Sym: imSym, TypeID: e.cgu.AddArrayType(e.imethodT, int64(n)),
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return imSym
}

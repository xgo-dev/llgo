// Package reflectdata emits target- and Go-version-accurate RTTI type
// descriptors, compiler-synthesized per-struct Eq/Hash routines, and interface
// itables/vtables during Stage 6 lowering (mirroring cmd/compile/internal/reflectdata).
package reflectdata

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures RTTI descriptor ABI layout for Go 1.24+ targets.
type Options struct {
	// Set only when IPA proves that the reachable program can omit full tables.
	PruneMethodTables bool
	Target            *target.Spec
	GoVersion         string
	CallConv          directive.CallConv
}

// Go internal/abi.Kind and TFlag constants (Go 1.24+).
const (
	abiKindDirectIface uint8 = 1 << 5

	tflagUncommon      uint8 = 1 << 0
	tflagExtraStar     uint8 = 1 << 1
	tflagNamed         uint8 = 1 << 2
	tflagRegularMemory uint8 = 1 << 3
)

var goirToABIKind = [...]uint8{
	goir.TypeBool:       1,
	goir.TypeInt:        2,
	goir.TypeInt8:       3,
	goir.TypeInt16:      4,
	goir.TypeInt32:      5,
	goir.TypeInt64:      6,
	goir.TypeUint:       7,
	goir.TypeUint8:      8,
	goir.TypeUint16:     9,
	goir.TypeUint32:     10,
	goir.TypeUint64:     11,
	goir.TypeUintptr:    12,
	goir.TypeFloat32:    13,
	goir.TypeFloat64:    14,
	goir.TypeComplex64:  15,
	goir.TypeComplex128: 16,
	goir.TypeArray:      17,
	goir.TypeChan:       18,
	goir.TypeFunc:       19,
	goir.TypeInterface:  20,
	goir.TypeMap:        21,
	goir.TypePointer:    22,
	goir.TypeSlice:      23,
	goir.TypeString:     24,
	goir.TypeStruct:     25,
	goir.TypeUnsafePtr:  26,
}

var symSanitizer = strings.NewReplacer(
	"*", "ptr_", "[", "lb_", "]", "rb_", "{", "lc_", "}", "rc_",
	"(", "lp_", ")", "rp_", ",", "_", ";", "_", ":", "_", " ", "_", "-", "_", ">", "_",
)

// TypeSymbol returns the deterministic canonical RTTI global symbol name for t.
func TypeSymbol(pkgPath string, t goir.Type) string { return "rtti.type." + canonicalTypeKey(t) }

// EqSymbol returns the deterministic canonical synthesized equality helper symbol for t.
func EqSymbol(pkgPath string, t goir.Type) string { return "rtti.eq." + canonicalTypeKey(t) }

// HashSymbol returns the deterministic canonical synthesized hash helper symbol for t.
func HashSymbol(pkgPath string, t goir.Type) string { return "rtti.hash." + canonicalTypeKey(t) }

func canonicalTypeKey(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	if name := t.Name(); name != "" {
		return symSanitizer.Replace(name)
	}
	return symSanitizer.Replace(canonicalTypeDesc(t, 0))
}

func canonicalTypeDesc(t goir.Type, depth int) string {
	if !t.Valid() {
		return "invalid"
	}
	if name := t.Name(); name != "" {
		return name
	}
	if depth > 8 {
		return t.Kind().String()
	}
	switch t.Kind() {
	case goir.TypePointer:
		return "*" + canonicalTypeDesc(t.Elem(), depth+1)
	case goir.TypeSlice:
		return "[]" + canonicalTypeDesc(t.Elem(), depth+1)
	case goir.TypeArray:
		return fmt.Sprintf("[%d]%s", t.ArrayLen(), canonicalTypeDesc(t.Elem(), depth+1))
	case goir.TypeMap:
		return fmt.Sprintf("map[%s]%s", canonicalTypeDesc(t.Key(), depth+1), canonicalTypeDesc(t.Elem(), depth+1))
	case goir.TypeChan:
		return fmt.Sprintf("chan(%d)%s", t.ChanDir(), canonicalTypeDesc(t.Elem(), depth+1))
	case goir.TypeVector:
		return fmt.Sprintf("vec[%d]%s", t.ArrayLen(), canonicalTypeDesc(t.Elem(), depth+1))
	case goir.TypeStruct:
		parts := make([]string, t.NumFields())
		for i := range parts {
			f := t.Field(i)
			name := f.Name
			if f.PkgPath != "" {
				name = f.PkgPath + "." + name
			}
			parts[i] = name + ":" + canonicalTypeDesc(t.FieldType(i), depth+1)
		}
		return "struct{" + strings.Join(parts, ";") + "}"
	case goir.TypeInterface:
		parts := make([]string, t.NumMethods())
		for i := range parts {
			m := t.Method(i)
			name := m.Name
			if m.PkgPath != "" {
				name = m.PkgPath + "." + name
			}
			parts[i] = name + ":" + canonicalTypeDesc(t.MethodSig(i), depth+1)
		}
		return "interface{" + strings.Join(parts, ";") + "}"
	case goir.TypeFunc:
		ps, rs := make([]string, t.NumParams()), make([]string, t.NumResults())
		for i := range ps {
			ps[i] = canonicalTypeDesc(t.Param(i), depth+1)
		}
		for i := range rs {
			rs[i] = canonicalTypeDesc(t.Result(i), depth+1)
		}
		s := "func(" + strings.Join(ps, ",") + ")->(" + strings.Join(rs, ",") + ")"
		if t.CallConv() != directive.CallConvGo {
			s += "[" + t.CallConv().String() + "]"
		}
		return s
	default:
		return t.Kind().String()
	}
}

func typeHash32(desc string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(desc))
	return h.Sum32()
}

// Lower populates RTTI globals, synthesized Eq/Hash functions, and itable
// descriptors in cgu for all reachable types in pkg.
func Lower(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("reflectdata: nil goir.Package")
	}
	if cgu == nil {
		return fmt.Errorf("reflectdata: nil lir.CGU")
	}
	if cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("reflectdata: unsupported CGU AddrSize %d", cgu.AddrSize)
	}
	if opts.Target != nil && opts.Target.PtrSize() != 0 && opts.Target.PtrSize() != cgu.AddrSize {
		return fmt.Errorf("reflectdata: Target.PtrSize %d disagrees with CGU.AddrSize %d", opts.Target.PtrSize(), cgu.AddrSize)
	}

	e := newEmitter(pkg, cgu, opts)
	e.collectConcreteMethods()
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		if t := pkg.Type(id); isDataType(t) {
			e.emitTypeDescriptor(t)
		}
	}
	e.emitItables()
	return nil
}

func isDataType(t goir.Type) bool {
	if !t.Valid() || !t.IsComplete() {
		return false
	}
	k := t.Kind()
	return k != goir.TypeVoid && k != goir.TypeMem && k != goir.TypeTuple
}

type concreteMethod struct {
	name string
	sym  string
	sig  goir.TypeID
}

type emitter struct {
	pkg         *goir.Package
	cgu         *lir.CGU
	opts        Options
	wordSize    int64
	addrSize    int64
	seenGlobals map[string]bool
	seenFuncs   map[string]bool
	methodsByTy map[string][]concreteMethod

	hasTypes                                                   bool
	voidT, i1T, i8T, i16T, i32T, i64T, f32T, f64T, ptrT, wordT lir.TypeID
	goPtrMemT, rttiHdrT, fieldEntryT, methodEntryT, imethodT   lir.TypeID
	rttiHdrSize, fieldEntrySz, methodEntrySz, imethodSz        int64
}

func newEmitter(pkg *goir.Package, cgu *lir.CGU, opts Options) *emitter {
	sg := make(map[string]bool, len(cgu.Globals)+pkg.NumTypes()*4)
	for i := range cgu.Globals {
		sg[cgu.Globals[i].Sym] = true
	}
	sf := make(map[string]bool, len(cgu.Funcs)+pkg.NumTypes()*2)
	for _, f := range cgu.Funcs {
		sf[f.Spec.Sym] = true
	}
	return &emitter{
		pkg: pkg, cgu: cgu, opts: opts,
		wordSize: pkg.WordSize(), addrSize: cgu.AddrSize,
		seenGlobals: sg, seenFuncs: sf,
		methodsByTy: make(map[string][]concreteMethod),
	}
}

func (e *emitter) ensureTypes() {
	if e.hasTypes {
		return
	}
	e.hasTypes = true
	ws, as := e.wordSize, e.addrSize
	e.voidT = e.cgu.AddType(lir.PhysVoid, 0, 1)
	e.i1T = e.cgu.AddType(lir.PhysI1, 1, 1)
	e.i8T = e.cgu.AddType(lir.PhysI8, 1, 1)
	e.i16T = e.cgu.AddType(lir.PhysI16, 2, 2)
	e.i32T = e.cgu.AddType(lir.PhysI32, 4, 4)
	e.i64T = e.cgu.AddType(lir.PhysI64, 8, ws)
	e.f32T = e.cgu.AddType(lir.PhysF32, 4, 4)
	e.f64T = e.cgu.AddType(lir.PhysF64, 8, ws)
	e.ptrT = e.cgu.AddType(lir.PhysPtr, as, as)
	e.wordT = e.i32T
	if ws == 8 {
		e.wordT = e.i64T
	}
	e.goPtrMemT = e.ptrT
	if ws == 8 && as == 4 {
		e.goPtrMemT = e.cgu.AddStructType(8, 8, false, e.ptrT, e.i32T)
	}
	// RTTI header (72B on ws=8, 44B on ws=4): Size, PtrBytes, Hash, TFlag, Align,
	// FieldAlign, Kind, Equal, HashFn, GCData, Name, Extra, MethodCount, FieldCount.
	e.rttiHdrSize = 7*ws + 16
	e.rttiHdrT = e.cgu.AddStructType(
		e.rttiHdrSize, ws, false,
		e.wordT, e.wordT, e.i32T, e.i8T, e.i8T, e.i8T, e.i8T,
		e.goPtrMemT, e.goPtrMemT, e.goPtrMemT, e.goPtrMemT, e.goPtrMemT,
		e.i32T, e.i32T,
	)
	e.fieldEntrySz = 3 * ws
	e.fieldEntryT = e.cgu.AddStructType(e.fieldEntrySz, ws, false, e.goPtrMemT, e.goPtrMemT, e.wordT)
	e.methodEntrySz = 3 * ws
	e.methodEntryT = e.cgu.AddStructType(e.methodEntrySz, ws, false, e.goPtrMemT, e.goPtrMemT, e.goPtrMemT)
	e.imethodSz = 2 * ws
	e.imethodT = e.cgu.AddStructType(e.imethodSz, ws, false, e.goPtrMemT, e.goPtrMemT)
}

func (e *emitter) putWord(dst []byte, v uint64) {
	if e.wordSize == 8 {
		binary.LittleEndian.PutUint64(dst, v)
	} else {
		binary.LittleEndian.PutUint32(dst, uint32(v))
	}
}

func (e *emitter) addGlobalIfNew(g lir.Global) {
	if e.seenGlobals[g.Sym] {
		return
	}
	e.seenGlobals[g.Sym] = true
	e.cgu.Globals = append(e.cgu.Globals, g)
}

func (e *emitter) emitCString(sym, text string) string {
	e.ensureTypes()
	if !e.seenGlobals[sym] {
		raw := append([]byte(text), 0)
		e.addGlobalIfNew(lir.Global{
			Sym: sym, TypeID: e.cgu.AddArrayType(e.i8T, int64(len(raw))),
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: 1, Data: raw,
		})
	}
	return sym
}

func (e *emitter) collectConcreteMethods() {
	seen := make(map[string]map[string]bool)
	add := func(recv, mname, sym string, sig goir.TypeID) {
		if recv == "" || mname == "" || sym == "" {
			return
		}
		if seen[recv] == nil {
			seen[recv] = make(map[string]bool)
		}
		if seen[recv][mname] {
			return
		}
		seen[recv][mname] = true
		e.methodsByTy[recv] = append(e.methodsByTy[recv], concreteMethod{name: mname, sym: sym, sig: sig})
	}
	for i := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(i)
		if recv, mname, ok := parseMethodSym(fn.Sym()); ok {
			add(recv, mname, fn.Sym(), fn.SigID())
			if strings.HasPrefix(recv, "*") {
				add(strings.TrimPrefix(recv, "*"), mname, fn.Sym(), fn.SigID())
			}
		}
	}
	if sum := e.pkg.Summary(); sum != nil {
		for _, impl := range sum.BoxedImpls {
			if recv, mname, ok := parseMethodSym(impl.ConcreteMethod); ok {
				add(recv, mname, impl.ConcreteMethod, 0)
				if strings.HasPrefix(recv, "*") {
					add(strings.TrimPrefix(recv, "*"), mname, impl.ConcreteMethod, 0)
				}
			}
		}
	}
	for k := range e.methodsByTy {
		slices.SortFunc(e.methodsByTy[k], func(a, b concreteMethod) int { return cmp.Compare(a.name, b.name) })
	}
}

func parseMethodSym(sym string) (recv, method string, ok bool) {
	if !strings.HasPrefix(sym, "(") {
		return "", "", false
	}
	closeIdx := strings.Index(sym, ").")
	if closeIdx <= 1 || closeIdx+2 >= len(sym) {
		return "", "", false
	}
	return sym[1:closeIdx], sym[closeIdx+2:], true
}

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
	case goir.TypeArray:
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

func (e *emitter) emitTypeDescriptor(t goir.Type) {
	e.ensureTypes()
	sym := TypeSymbol(e.pkg.PkgPath(), t)
	if e.seenGlobals[sym] {
		return
	}

	ws := e.wordSize
	desc := canonicalTypeDesc(t, 0)
	nameSym := e.emitCString(sym+"$name", desc)
	ptrData := e.ptrBytes(t)

	var gcDataSym string
	if ptrData > 0 {
		nBytes := max(((ptrData+ws-1)/ws+7)/8, 1)
		bitmap := make([]byte, nBytes)
		e.markGCBitmap(t, 0, bitmap)
		gcDataSym = sym + "$gcdata"
		e.addGlobalIfNew(lir.Global{
			Sym: gcDataSym, TypeID: e.cgu.AddArrayType(e.i8T, int64(len(bitmap))),
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: 1, Data: bitmap,
		})
	}

	var eqSym, hashSym string
	if isComparable(t) && (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Name() != "") {
		eqSym = e.synthesizeEq(t)
		hashSym = e.synthesizeHash(t)
	}

	tflag := tflagExtraStar
	if t.Name() != "" {
		tflag |= tflagNamed
	}
	if isRegularMemory(t) {
		tflag |= tflagRegularMemory
	}

	var extraSym string
	var methodCount, fieldCount uint32
	switch t.Kind() {
	case goir.TypeStruct:
		fieldCount = uint32(t.NumFields())
		extraSym = e.emitStructFields(sym, t)
		if !e.opts.PruneMethodTables && t.Name() != "" {
			if methods := e.methodsByTy[t.Name()]; len(methods) > 0 {
				tflag |= tflagUncommon
				methodCount = uint32(len(methods))
				if mSym := e.emitConcreteMethodTable(sym, methods); extraSym == "" {
					extraSym = mSym
				}
			}
		}
	case goir.TypeInterface:
		methodCount = uint32(t.NumMethods())
		extraSym = e.emitInterfaceMethods(sym, t)
	default:
		if !e.opts.PruneMethodTables && t.Name() != "" {
			if methods := e.methodsByTy[t.Name()]; len(methods) > 0 {
				tflag |= tflagUncommon
				methodCount = uint32(len(methods))
				extraSym = e.emitConcreteMethodTable(sym, methods)
			}
		}
	}

	data := make([]byte, e.rttiHdrSize)
	e.putWord(data[0:ws], uint64(t.Size()))
	e.putWord(data[ws:2*ws], uint64(ptrData))
	binary.LittleEndian.PutUint32(data[2*ws:2*ws+4], typeHash32(desc))
	data[2*ws+4] = tflag
	data[2*ws+5] = uint8(max(t.Align(), 1))
	data[2*ws+6] = uint8(max(t.Align(), 1))
	data[2*ws+7] = e.abiKind(t)
	binary.LittleEndian.PutUint32(data[7*ws+8:7*ws+12], methodCount)
	binary.LittleEndian.PutUint32(data[7*ws+12:7*ws+16], fieldCount)

	var relocs []lir.Reloc
	for i, targetSym := range []string{eqSym, hashSym, gcDataSym, nameSym, extraSym} {
		if targetSym != "" {
			relocs = append(relocs, lir.Reloc{Offset: int64(2+i)*ws + 8, Sym: targetSym, Kind: lir.RelocAbsPtr})
		}
	}
	e.addGlobalIfNew(lir.Global{
		Sym: sym, TypeID: e.rttiHdrT, Linkage: lir.LinkOnceODR,
		Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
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
			lir.Reloc{Offset: base + ws, Sym: TypeSymbol(e.pkg.PkgPath(), t.FieldType(i)), Kind: lir.RelocAbsPtr},
		)
		e.putWord(data[base+2*ws:base+3*ws], uint64(f.Offset))
	}
	e.addGlobalIfNew(lir.Global{
		Sym: fieldsSym, TypeID: e.cgu.AddArrayType(e.fieldEntryT, int64(n)),
		Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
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
		if m.sig != 0 && int(m.sig) < e.pkg.NumTypes() {
			relocs = append(relocs, lir.Reloc{Offset: base + ws, Sym: TypeSymbol(e.pkg.PkgPath(), e.pkg.Type(m.sig)), Kind: lir.RelocAbsPtr})
		}
		relocs = append(relocs, lir.Reloc{Offset: base + 2*ws, Sym: m.sym, Kind: lir.RelocAbsPtr})
	}
	e.addGlobalIfNew(lir.Global{
		Sym: mSym, TypeID: e.cgu.AddArrayType(e.methodEntryT, int64(n)),
		Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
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
			lir.Reloc{Offset: base + ws, Sym: TypeSymbol(e.pkg.PkgPath(), t.MethodSig(i)), Kind: lir.RelocAbsPtr},
		)
	}
	e.addGlobalIfNew(lir.Global{
		Sym: imSym, TypeID: e.cgu.AddArrayType(e.imethodT, int64(n)),
		Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return imSym
}

func addNoUnwindCall(fn *lir.Func, blk lir.BlockID, resT lir.TypeID, sym string, args ...lir.ValueID) lir.ValueID {
	v := fn.AddValue(blk, lir.OpCall, resT, 0, sym, args...)
	fn.Value(v).Flags |= lir.FlagNoUnwind
	return v
}

// synthesizeEq emits a deterministic by-address equality helper `func(a, b ptr) i1`.
// Operands are passed by PhysPtr so >64B structs/arrays pass VerifyAggregateLimit(64).
func (e *emitter) synthesizeEq(t goir.Type) string {
	sym := EqSymbol(e.pkg.PkgPath(), t)
	if e.seenFuncs[sym] {
		return sym
	}
	e.seenFuncs[sym] = true
	e.ensureTypes()
	if !isRegularMemory(t) {
		e.ensureChildHelpers(t, true)
	}

	roPtr := lir.ParamSpec{TypeID: e.ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly}
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     sym,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{roPtr, roPtr}, Results: []lir.TypeID{e.i1T}},
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: lir.AttrNoUnwind,
	})
	b0 := fn.AddBlock()
	pa := fn.AddValue(b0, lir.OpParam, e.ptrT, 0, "a")
	pb := fn.AddValue(b0, lir.OpParam, e.ptrT, 1, "b")

	if t.Size() == 0 {
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{fn.AddValue(b0, lir.OpConstInt, e.i1T, 1, "")}, nil)
		return sym
	}
	if isRegularMemory(t) {
		sz := fn.AddValue(b0, lir.OpConstInt, e.wordT, t.Size(), "")
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{addNoUnwindCall(fn, b0, e.i1T, "runtime.memequal", pa, pb, sz)}, nil)
		return sym
	}

	switch t.Kind() {
	case goir.TypeStruct:
		var bFalse lir.BlockID
		hasFalse, cur := false, b0
		for i := range t.NumFields() {
			f, ft := t.Field(i), t.FieldType(i)
			if f.Name == "_" || ft.Size() == 0 {
				continue
			}
			if !hasFalse {
				bFalse = fn.AddBlock()
				fn.SetBlock(bFalse, lir.BlockRet, []lir.ValueID{fn.AddValue(bFalse, lir.OpConstInt, e.i1T, 0, "")}, nil)
				hasFalse = true
			}
			fa := fn.AddValue(cur, lir.OpFieldPtr, e.ptrT, f.Offset, "", pa)
			fb := fn.AddValue(cur, lir.OpFieldPtr, e.ptrT, f.Offset, "", pb)
			next := fn.AddBlock()
			fn.SetBlock(cur, lir.BlockIf, []lir.ValueID{e.emitValueEq(fn, cur, ft, fa, fb)}, []lir.BlockID{next, bFalse})
			cur = next
		}
		fn.SetBlock(cur, lir.BlockRet, []lir.ValueID{fn.AddValue(cur, lir.OpConstInt, e.i1T, 1, "")}, nil)

	case goir.TypeArray:
		elem := t.Elem()
		bLoop, bBody, bNext, bTrue, bFalse := fn.AddBlock(), fn.AddBlock(), fn.AddBlock(), fn.AddBlock(), fn.AddBlock()
		zero := fn.AddValue(b0, lir.OpConstInt, e.wordT, 0, "")
		limit := fn.AddValue(b0, lir.OpConstInt, e.wordT, t.ArrayLen(), "")
		one := fn.AddValue(b0, lir.OpConstInt, e.wordT, 1, "")
		fn.SetBlock(b0, lir.BlockPlain, nil, []lir.BlockID{bLoop})

		idxPhi := fn.AddValue(bLoop, lir.OpPhi, e.wordT, 0, "")
		cond := fn.AddValue(bLoop, lir.OpICmp, e.i1T, lir.ICmpSLT, "", idxPhi, limit)
		fn.SetBlock(bLoop, lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{bBody, bTrue})

		ea := fn.AddValue(bBody, lir.OpGEP, e.ptrT, elem.Size(), "", pa, idxPhi)
		eb := fn.AddValue(bBody, lir.OpGEP, e.ptrT, elem.Size(), "", pb, idxPhi)
		fn.SetBlock(bBody, lir.BlockIf, []lir.ValueID{e.emitValueEq(fn, bBody, elem, ea, eb)}, []lir.BlockID{bNext, bFalse})

		nextIdx := fn.AddValue(bNext, lir.OpIAdd, e.wordT, 0, "", idxPhi, one)
		fn.SetBlock(bNext, lir.BlockPlain, nil, []lir.BlockID{bLoop})
		fn.SetValueArgs(idxPhi, zero, nextIdx)

		fn.SetBlock(bTrue, lir.BlockRet, []lir.ValueID{fn.AddValue(bTrue, lir.OpConstInt, e.i1T, 1, "")}, nil)
		fn.SetBlock(bFalse, lir.BlockRet, []lir.ValueID{fn.AddValue(bFalse, lir.OpConstInt, e.i1T, 0, "")}, nil)

	default:
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{e.emitValueEq(fn, b0, t, pa, pb)}, nil)
	}
	return sym
}

func (e *emitter) ensureChildHelpers(t goir.Type, eq bool) {
	visit := func(ct goir.Type) {
		if (ct.Kind() == goir.TypeStruct || ct.Kind() == goir.TypeArray) && !isRegularMemory(ct) {
			if eq {
				e.synthesizeEq(ct)
			} else {
				e.synthesizeHash(ct)
			}
		}
	}
	switch t.Kind() {
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" {
				visit(t.FieldType(i))
			}
		}
	case goir.TypeArray:
		visit(t.Elem())
	}
}

func (e *emitter) emitValueEq(fn *lir.Func, blk lir.BlockID, t goir.Type, pa, pb lir.ValueID) lir.ValueID {
	switch t.Kind() {
	case goir.TypeFloat32, goir.TypeFloat64:
		ft, align := e.f32T, int64(4)
		if t.Kind() == goir.TypeFloat64 {
			ft, align = e.f64T, e.wordSize
		}
		va := fn.AddValue(blk, lir.OpLoad, ft, align, "", pa)
		vb := fn.AddValue(blk, lir.OpLoad, ft, align, "", pb)
		return fn.AddValue(blk, lir.OpFCmp, e.i1T, lir.FCmpOEQ, "", va, vb)
	case goir.TypeComplex64, goir.TypeComplex128:
		ft, align, step := e.f32T, int64(4), int64(4)
		if t.Kind() == goir.TypeComplex128 {
			ft, align, step = e.f64T, e.wordSize, 8
		}
		eqR := fn.AddValue(blk, lir.OpFCmp, e.i1T, lir.FCmpOEQ, "",
			fn.AddValue(blk, lir.OpLoad, ft, align, "", pa),
			fn.AddValue(blk, lir.OpLoad, ft, align, "", pb))
		eqI := fn.AddValue(blk, lir.OpFCmp, e.i1T, lir.FCmpOEQ, "",
			fn.AddValue(blk, lir.OpLoad, ft, align, "", fn.AddValue(blk, lir.OpFieldPtr, e.ptrT, step, "", pa)),
			fn.AddValue(blk, lir.OpLoad, ft, align, "", fn.AddValue(blk, lir.OpFieldPtr, e.ptrT, step, "", pb)))
		return fn.AddValue(blk, lir.OpAnd, e.i1T, 0, "", eqR, eqI)
	case goir.TypeString:
		return addNoUnwindCall(fn, blk, e.i1T, "runtime.strequal", pa, pb)
	case goir.TypeInterface:
		helper := "runtime.ifaceeq"
		if t.IsEmptyInterface() {
			helper = "runtime.efaceeq"
		}
		return addNoUnwindCall(fn, blk, e.i1T, helper, pa, pb)
	case goir.TypeStruct, goir.TypeArray:
		if isRegularMemory(t) {
			sz := fn.AddValue(blk, lir.OpConstInt, e.wordT, t.Size(), "")
			return addNoUnwindCall(fn, blk, e.i1T, "runtime.memequal", pa, pb, sz)
		}
		return addNoUnwindCall(fn, blk, e.i1T, EqSymbol(e.pkg.PkgPath(), t), pa, pb)
	default:
		pt := e.scalarPhysType(t)
		align := max(t.Align(), 1)
		return fn.AddValue(blk, lir.OpICmp, e.i1T, lir.ICmpEQ, "",
			fn.AddValue(blk, lir.OpLoad, pt, align, "", pa),
			fn.AddValue(blk, lir.OpLoad, pt, align, "", pb))
	}
}

// synthesizeHash emits a deterministic by-address hash helper `func(p ptr, seed word) word`.
func (e *emitter) synthesizeHash(t goir.Type) string {
	sym := HashSymbol(e.pkg.PkgPath(), t)
	if e.seenFuncs[sym] {
		return sym
	}
	e.seenFuncs[sym] = true
	e.ensureTypes()
	if !isRegularMemory(t) {
		e.ensureChildHelpers(t, false)
	}

	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym: sym,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: e.ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly}, {TypeID: e.wordT}},
			Results:  []lir.TypeID{e.wordT},
		},
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: lir.AttrNoUnwind,
	})
	b0 := fn.AddBlock()
	p := fn.AddValue(b0, lir.OpParam, e.ptrT, 0, "p")
	seed := fn.AddValue(b0, lir.OpParam, e.wordT, 1, "seed")

	if t.Size() == 0 {
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{seed}, nil)
		return sym
	}
	if isRegularMemory(t) {
		sz := fn.AddValue(b0, lir.OpConstInt, e.wordT, t.Size(), "")
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{addNoUnwindCall(fn, b0, e.wordT, "runtime.memhash", p, seed, sz)}, nil)
		return sym
	}

	switch t.Kind() {
	case goir.TypeStruct:
		h := seed
		for i := range t.NumFields() {
			f, ft := t.Field(i), t.FieldType(i)
			if f.Name == "_" || ft.Size() == 0 {
				continue
			}
			h = e.emitValueHash(fn, b0, ft, fn.AddValue(b0, lir.OpFieldPtr, e.ptrT, f.Offset, "", p), h)
		}
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{h}, nil)

	case goir.TypeArray:
		elem := t.Elem()
		bLoop, bBody, bDone := fn.AddBlock(), fn.AddBlock(), fn.AddBlock()
		zero := fn.AddValue(b0, lir.OpConstInt, e.wordT, 0, "")
		limit := fn.AddValue(b0, lir.OpConstInt, e.wordT, t.ArrayLen(), "")
		one := fn.AddValue(b0, lir.OpConstInt, e.wordT, 1, "")
		fn.SetBlock(b0, lir.BlockPlain, nil, []lir.BlockID{bLoop})

		idxPhi := fn.AddValue(bLoop, lir.OpPhi, e.wordT, 0, "")
		hPhi := fn.AddValue(bLoop, lir.OpPhi, e.wordT, 0, "")
		cond := fn.AddValue(bLoop, lir.OpICmp, e.i1T, lir.ICmpSLT, "", idxPhi, limit)
		fn.SetBlock(bLoop, lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{bBody, bDone})

		ep := fn.AddValue(bBody, lir.OpGEP, e.ptrT, elem.Size(), "", p, idxPhi)
		nextH := e.emitValueHash(fn, bBody, elem, ep, hPhi)
		nextIdx := fn.AddValue(bBody, lir.OpIAdd, e.wordT, 0, "", idxPhi, one)
		fn.SetBlock(bBody, lir.BlockPlain, nil, []lir.BlockID{bLoop})
		fn.SetValueArgs(idxPhi, zero, nextIdx)
		fn.SetValueArgs(hPhi, seed, nextH)

		fn.SetBlock(bDone, lir.BlockRet, []lir.ValueID{hPhi}, nil)

	default:
		fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{e.emitValueHash(fn, b0, t, p, seed)}, nil)
	}
	return sym
}

var hashHelperByKind = map[goir.TypeKind]string{
	goir.TypeFloat32:    "runtime.f32hash",
	goir.TypeFloat64:    "runtime.f64hash",
	goir.TypeComplex64:  "runtime.c64hash",
	goir.TypeComplex128: "runtime.c128hash",
	goir.TypeString:     "runtime.strhash",
}

func (e *emitter) emitValueHash(fn *lir.Func, blk lir.BlockID, t goir.Type, p, h lir.ValueID) lir.ValueID {
	if helper, ok := hashHelperByKind[t.Kind()]; ok {
		return addNoUnwindCall(fn, blk, e.wordT, helper, p, h)
	}
	if t.Kind() == goir.TypeInterface {
		helper := "runtime.ifacehash"
		if t.IsEmptyInterface() {
			helper = "runtime.efacehash"
		}
		return addNoUnwindCall(fn, blk, e.wordT, helper, p, h)
	}
	if (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray) && !isRegularMemory(t) {
		return addNoUnwindCall(fn, blk, e.wordT, HashSymbol(e.pkg.PkgPath(), t), p, h)
	}
	sz := fn.AddValue(blk, lir.OpConstInt, e.wordT, t.Size(), "")
	return addNoUnwindCall(fn, blk, e.wordT, "runtime.memhash", p, h, sz)
}

func (e *emitter) scalarPhysType(t goir.Type) lir.TypeID {
	switch t.Kind() {
	case goir.TypeBool:
		return e.i1T
	case goir.TypeInt8, goir.TypeUint8:
		return e.i8T
	case goir.TypeInt16, goir.TypeUint16:
		return e.i16T
	case goir.TypeInt32, goir.TypeUint32:
		return e.i32T
	case goir.TypeInt64, goir.TypeUint64:
		return e.i64T
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		return e.wordT
	case goir.TypeFloat32:
		return e.f32T
	case goir.TypeFloat64:
		return e.f64T
	default:
		return e.ptrT
	}
}

func (e *emitter) emitItables() {
	e.ensureTypes()
	ws := e.wordSize
	type itabReq struct {
		sym, ifaceSym, concreteSym string
		hash                       uint32
		methods                    []string
	}
	var reqs []itabReq
	seenReq := make(map[string]bool)
	addReq := func(r itabReq) {
		if !seenReq[r.sym] {
			seenReq[r.sym] = true
			reqs = append(reqs, r)
		}
	}

	// 1. Boxed implementations recorded by Stage 2 in pkg.Summary().BoxedImpls.
	if sum := e.pkg.Summary(); sum != nil && len(sum.BoxedImpls) > 0 {
		impls := slices.Clone(sum.BoxedImpls)
		slices.SortFunc(impls, func(a, b goir.IfaceImpl) int {
			return cmp.Or(cmp.Compare(a.SlotKey, b.SlotKey), cmp.Compare(a.ConcreteMethod, b.ConcreteMethod))
		})
		for _, impl := range slices.Compact(impls) {
			recv, _, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				recv = impl.ConcreteMethod
			}
			addReq(itabReq{
				sym:         "rtti.itab." + symSanitizer.Replace(impl.SlotKey) + "." + symSanitizer.Replace(recv),
				ifaceSym:    "rtti.iface." + symSanitizer.Replace(impl.SlotKey),
				concreteSym: "rtti.type." + symSanitizer.Replace(recv),
				hash:        typeHash32(recv),
				methods:     []string{impl.ConcreteMethod},
			})
		}
	}

	// 2. Full-table mode: matching (non-empty interface, named concrete type) pairs in pkg.
	if !e.opts.PruneMethodTables {
		var ifaces, concretes []goir.Type
		for id := goir.TypeID(0); int(id) < e.pkg.NumTypes(); id++ {
			t := e.pkg.Type(id)
			if !isDataType(t) {
				continue
			}
			if t.Kind() == goir.TypeInterface && t.NumMethods() > 0 {
				ifaces = append(ifaces, t)
			} else if t.Name() != "" && t.Kind() != goir.TypeInterface {
				concretes = append(concretes, t)
			}
		}
		for _, iface := range ifaces {
			ifaceKey, ifaceSym := canonicalTypeKey(iface), TypeSymbol(e.pkg.PkgPath(), iface)
			for _, ct := range concretes {
				cMethods := e.methodsByTy[ct.Name()]
				if len(cMethods) < iface.NumMethods() {
					continue
				}
				byName := make(map[string]string, len(cMethods))
				for _, cm := range cMethods {
					byName[cm.name] = cm.sym
				}
				matched := make([]string, 0, iface.NumMethods())
				for mi := range iface.NumMethods() {
					msym, ok := byName[iface.Method(mi).Name]
					if !ok {
						matched = nil
						break
					}
					matched = append(matched, msym)
				}
				if len(matched) == iface.NumMethods() {
					addReq(itabReq{
						sym:         "rtti.itab." + ifaceKey + "." + symSanitizer.Replace(ct.Name()),
						ifaceSym:    ifaceSym,
						concreteSym: TypeSymbol(e.pkg.PkgPath(), ct),
						hash:        typeHash32(ct.Name()),
						methods:     matched,
					})
				}
			}
		}
	}

	// Emit Go abi.ITab layout: { Inter (goPtr), Type (goPtr), Hash (i32), Pad (i32), Fun ([N]goPtr) }.
	for _, r := range reqs {
		nFun := int64(len(r.methods))
		itabSize := 2*ws + 8 + nFun*ws
		itabT := e.cgu.AddStructType(itabSize, ws, false,
			e.goPtrMemT, e.goPtrMemT, e.i32T, e.i32T, e.cgu.AddArrayType(e.goPtrMemT, nFun))
		data := make([]byte, itabSize)
		binary.LittleEndian.PutUint32(data[2*ws:2*ws+4], r.hash)
		relocs := make([]lir.Reloc, 0, 2+len(r.methods))
		relocs = append(relocs,
			lir.Reloc{Offset: 0, Sym: r.ifaceSym, Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: ws, Sym: r.concreteSym, Kind: lir.RelocAbsPtr},
		)
		for i, mSym := range r.methods {
			relocs = append(relocs, lir.Reloc{Offset: 2*ws + 8 + int64(i)*ws, Sym: mSym, Kind: lir.RelocAbsPtr})
		}
		e.addGlobalIfNew(lir.Global{
			Sym: r.sym, TypeID: itabT, Linkage: lir.LinkOnceODR,
			Const: true, Align: int32(ws), Data: data, Relocs: relocs,
		})
	}
}

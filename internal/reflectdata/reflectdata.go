// Package reflectdata emits LLGo RTTI type descriptors, compiler-synthesized
// per-type Eq/Hash routines, and interface itables during Stage 6 lowering
// (mirroring cmd/compile/internal/reflectdata).
//
// Descriptor ABI notes:
//   - LLGo uses standard system linkers (ld64/lld) rather than Go's custom
//     linker, so type descriptors use direct RelocAbsPtr links (Equal, HashFn,
//     GCData, Name, Fields, Methods) instead of section-relative NameOff/
//     TypeOff/TextOff offsets.
//   - abi.Kind, TFlag, and abi.ITab ({Inter, Type, Hash uint32, Fun [N]uintptr})
//     follow Go 1.24+ layouts across LP64, Wasm32, and ILP32 targets.
//   - Synthesized by-address Eq/Hash routines call GOROOT runtime/alg.go
//     helpers (memequal, strequal, interequal, nilinterequal, memhash,
//     strhash, f32hash, f64hash, c64hash, c128hash, interhash, nilinterhash).
package reflectdata

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 6 RTTI, Eq/Hash, and itable emission.
type Options struct {
	// Set only when IPA proves that the reachable program can omit full tables.
	PruneMethodTables bool
	Target            *target.Spec
	// GoVersion is reserved for future Go-version-specific RTTI ABI variations.
	GoVersion string
	// CallConv selects the calling convention for synthesized Eq/Hash routines
	// (defaults to lir.CCGo when CallConvGo / zero).
	CallConv directive.CallConv
}

// Go internal/abi.Kind (1..26), LLGo SIMD vector kind (27), and TFlag constants.
const (
	abiKindVector      uint8 = 27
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
	goir.TypeVector:     abiKindVector,
}

// TypeSymbol returns the deterministic canonical RTTI global symbol name for t.
func TypeSymbol(pkgPath string, t goir.Type) string { return "rtti.type." + canonicalTypeKey(t) }

// ITabSymbol returns the deterministic canonical itable global symbol name for
// (iface, concrete).
func ITabSymbol(iface, concrete goir.Type) string {
	return "rtti.itab." + canonicalTypeKey(iface) + "." + canonicalTypeKey(concrete)
}

// TypeSymbolForReceiver returns the canonical RTTI global symbol name matching
// TypeSymbol for a named concrete receiver ("pkg.T") or pointer receiver ("*pkg.T"),
// used when resolving guarded devirtualization type checks (`$type.<recv>`).
func TypeSymbolForReceiver(recv string) string {
	if strings.HasPrefix(recv, "*") {
		elem := recv[1:]
		desc := "*N(" + strconv.Quote(elem) + ")"
		sum := sha256.Sum256([]byte(desc))
		return "rtti.type." + sanitizeHint(goir.TypePointer.String()) + "." + hex.EncodeToString(sum[:12])
	}
	desc := "N(" + strconv.Quote(recv) + ")"
	sum := sha256.Sum256([]byte(desc))
	return "rtti.type." + sanitizeHint(recv) + "." + hex.EncodeToString(sum[:12])
}

// EqSymbol returns the deterministic canonical synthesized equality helper symbol for t.
func EqSymbol(pkgPath string, t goir.Type) string { return "rtti.eq." + canonicalTypeKey(t) }

// HashSymbol returns the deterministic canonical synthesized hash helper symbol for t.
func HashSymbol(pkgPath string, t goir.Type) string { return "rtti.hash." + canonicalTypeKey(t) }

func sanitizeHint(s string) string {
	var b strings.Builder
	b.Grow(min(len(s), 40))
	for i := range len(s) {
		if b.Len() >= 40 {
			break
		}
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "type"
	}
	return b.String()
}

func keyFromCanonicalDesc(t goir.Type, desc string) string {
	if !t.Valid() {
		return "invalid"
	}
	hint := t.Name()
	if hint == "" {
		hint = t.Kind().String()
	}
	sum := sha256.Sum256([]byte(desc))
	return sanitizeHint(hint) + "." + hex.EncodeToString(sum[:12])
}

func canonicalTypeKey(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	return keyFromCanonicalDesc(t, encodeCanonicalType(t, nil))
}

// encodeCanonicalType produces an injective, cycle-safe, untruncated structural
// encoding of t capturing all Go type-identity attributes (names, unexported
// package paths, embedded flags, struct tags, HostLayout, variadic, callconv).
func encodeCanonicalType(t goir.Type, active map[goir.TypeID]int) string {
	if !t.Valid() {
		return "invalid"
	}
	if name := t.Name(); name != "" {
		return "N(" + strconv.Quote(name) + ")"
	}
	if d, ok := active[t.ID()]; ok {
		return "$rec(" + strconv.Itoa(d) + ")"
	}
	if active == nil {
		active = make(map[goir.TypeID]int, 4)
	}
	active[t.ID()] = len(active)
	defer delete(active, t.ID())

	switch t.Kind() {
	case goir.TypePointer:
		return "*" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeSlice:
		return "[]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeArray:
		return "[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeVector:
		return "vec[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeMap:
		return "map[" + encodeCanonicalType(t.Key(), active) + "]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeChan:
		return "chan(" + strconv.Itoa(int(t.ChanDir())) + ")" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeStruct:
		var sb strings.Builder
		if t.HasHostLayout() {
			sb.WriteString("hoststruct{")
		} else {
			sb.WriteString("struct{")
		}
		for i := range t.NumFields() {
			if i > 0 {
				sb.WriteByte(';')
			}
			f := t.Field(i)
			sb.WriteString(strconv.Quote(f.Name))
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(f.PkgPath))
			sb.WriteByte(':')
			if f.Embedded {
				sb.WriteByte('1')
			} else {
				sb.WriteByte('0')
			}
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(f.Tag))
			sb.WriteByte(':')
			sb.WriteString(encodeCanonicalType(t.FieldType(i), active))
		}
		sb.WriteByte('}')
		return sb.String()
	case goir.TypeInterface:
		var sb strings.Builder
		sb.WriteString("interface{")
		for i := range t.NumMethods() {
			if i > 0 {
				sb.WriteByte(';')
			}
			m := t.Method(i)
			sb.WriteString(strconv.Quote(m.Name))
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(m.PkgPath))
			sb.WriteByte(':')
			sb.WriteString(encodeCanonicalType(t.MethodSig(i), active))
		}
		sb.WriteByte('}')
		return sb.String()
	case goir.TypeFunc:
		var sb strings.Builder
		sb.WriteString("func(")
		for i := range t.NumParams() {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(encodeCanonicalType(t.Param(i), active))
		}
		if t.IsVariadic() {
			sb.WriteString("...")
		}
		sb.WriteString(")->(")
		for i := range t.NumResults() {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(encodeCanonicalType(t.Result(i), active))
		}
		sb.WriteByte(')')
		if t.CallConv() != directive.CallConvGo {
			sb.WriteByte('[')
			sb.WriteString(t.CallConv().String())
			sb.WriteByte(']')
		}
		return sb.String()
	default:
		return t.Kind().String()
	}
}

func typeHash32(desc string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(desc))
	return h.Sum32()
}

func alignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func lowerCallConv(cc directive.CallConv) lir.CallConv {
	switch cc {
	case directive.CallConvCdecl:
		return lir.CCC
	case directive.CallConvStdcall:
		return lir.CCStdcall
	default:
		return lir.CCGo
	}
}

func isExportedName(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return r != utf8.RuneError && unicode.IsUpper(r)
}

func methodKey(name, pkgPath string) string {
	if isExportedName(name) {
		return name
	}
	return pkgPath + "." + name
}

func parseRecvPkgPath(recv, fallback string) string {
	base := strings.TrimPrefix(recv, "*")
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		return base[:dot]
	}
	return fallback
}

func typeMethodSetKey(t goir.Type) string {
	if !t.Valid() || t.Kind() == goir.TypeInterface {
		return ""
	}
	if name := t.Name(); name != "" {
		return name
	}
	if t.Kind() == goir.TypePointer {
		elem := t.Elem()
		if elem.Valid() && elem.Name() != "" && elem.Kind() != goir.TypeInterface {
			return "*" + elem.Name()
		}
	}
	return ""
}

// Lower populates LLGo RTTI globals, synthesized Eq/Hash functions, and itable
// descriptors in cgu for all complete data types in pkg.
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
	if pkg.AddrSize() != cgu.AddrSize {
		return fmt.Errorf("reflectdata: pkg.AddrSize %d disagrees with CGU.AddrSize %d", pkg.AddrSize(), cgu.AddrSize)
	}
	if opts.Target != nil && opts.Target.PtrSize() != 0 && opts.Target.PtrSize() != cgu.AddrSize {
		return fmt.Errorf("reflectdata: Target.PtrSize %d disagrees with CGU.AddrSize %d", opts.Target.PtrSize(), cgu.AddrSize)
	}

	e := newEmitter(pkg, cgu, opts)
	e.collectConcreteMethods()
	for i := range pkg.NumTypes() {
		id := goir.TypeID(i)
		if t := pkg.Type(id); isDataType(t) {
			if err := e.emitTypeDescriptor(t); err != nil {
				return err
			}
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
	name    string
	pkgPath string
	sym     string
	sig     goir.TypeID
}

type emitter struct {
	pkg          *goir.Package
	cgu          *lir.CGU
	opts         Options
	summary      *goir.RawSummary
	callConv     lir.CallConv
	wordSize     int64
	addrSize     int64
	seenGlobals  map[string]bool
	seenFuncs    map[string]bool
	symCanonical map[string]string
	descCache    map[goir.TypeID]string
	keyCache     map[goir.TypeID]string
	methodsByTy  map[string][]concreteMethod
	emittedTypes []goir.Type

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
		pkg:          pkg,
		cgu:          cgu,
		opts:         opts,
		summary:      pkg.Summary(),
		callConv:     lowerCallConv(opts.CallConv),
		wordSize:     pkg.WordSize(),
		addrSize:     cgu.AddrSize,
		seenGlobals:  sg,
		seenFuncs:    sf,
		symCanonical: make(map[string]string, pkg.NumTypes()),
		descCache:    make(map[goir.TypeID]string, pkg.NumTypes()),
		keyCache:     make(map[goir.TypeID]string, pkg.NumTypes()),
		methodsByTy:  make(map[string][]concreteMethod),
	}
}

func (e *emitter) typeDesc(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	if d, ok := e.descCache[t.ID()]; ok {
		return d
	}
	d := encodeCanonicalType(t, nil)
	e.descCache[t.ID()] = d
	return d
}

func (e *emitter) typeKey(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	if k, ok := e.keyCache[t.ID()]; ok {
		return k
	}
	k := keyFromCanonicalDesc(t, e.typeDesc(t))
	e.keyCache[t.ID()] = k
	return k
}

func (e *emitter) typeSym(t goir.Type) string { return "rtti.type." + e.typeKey(t) }
func (e *emitter) eqSym(t goir.Type) string   { return "rtti.eq." + e.typeKey(t) }
func (e *emitter) hashSym(t goir.Type) string { return "rtti.hash." + e.typeKey(t) }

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
	// LLGo direct-pointer RTTI header (80 B on ws=8, 48 B on ws=4):
	//   [0..ws)          Size
	//   [ws..2*ws)       PtrBytes
	//   [2*ws..2*ws+4)   Hash
	//   [2*ws+4..2*ws+8) TFlag, Align, FieldAlign, Kind
	//   [2*ws+8..8*ws+8) Equal, HashFn, GCData, Name, Fields, Methods (6 goPtrs)
	//   [8*ws+8..8*ws+16) MethodCount, FieldCount (2 i32s)
	e.rttiHdrSize = 8*ws + 16
	e.rttiHdrT = e.cgu.AddStructType(
		e.rttiHdrSize, ws, false,
		e.wordT, e.wordT, e.i32T, e.i8T, e.i8T, e.i8T, e.i8T,
		e.goPtrMemT, e.goPtrMemT, e.goPtrMemT, e.goPtrMemT, e.goPtrMemT, e.goPtrMemT,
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

// collectConcreteMethods indexes methods strictly under their declared receiver
// type key (`T` for value receivers, `*T` for pointer receivers). Pointer-receiver
// methods are NEVER copied into value type `T`'s method set.
func (e *emitter) collectConcreteMethods() {
	seen := make(map[string]map[string]bool)
	for i := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(i)
		recv, mname, ok := parseMethodSym(fn.Sym())
		if !ok {
			continue
		}
		mPkg := parseRecvPkgPath(recv, e.pkg.PkgPath())
		mk := methodKey(mname, mPkg)
		if seen[recv] == nil {
			seen[recv] = make(map[string]bool)
		}
		if seen[recv][mk] {
			continue
		}
		seen[recv][mk] = true
		e.methodsByTy[recv] = append(e.methodsByTy[recv], concreteMethod{
			name:    mname,
			pkgPath: mPkg,
			sym:     fn.Sym(),
			sig:     fn.SigID(),
		})
	}
	for k := range e.methodsByTy {
		slices.SortFunc(e.methodsByTy[k], func(a, b concreteMethod) int {
			return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.pkgPath, b.pkgPath))
		})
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

// methodSigMatches reports whether concrete method function signature fnSig
// (whose Param(0) is the receiver) matches interface method signature ifaceSig.
func methodSigMatches(fnSig, ifaceSig goir.Type) bool {
	if !fnSig.Valid() || !ifaceSig.Valid() {
		return false
	}
	if fnSig.Kind() != goir.TypeFunc || ifaceSig.Kind() != goir.TypeFunc {
		return false
	}
	if fnSig.NumParams() != 1+ifaceSig.NumParams() || fnSig.NumResults() != ifaceSig.NumResults() {
		return false
	}
	if fnSig.IsVariadic() != ifaceSig.IsVariadic() || fnSig.CallConv() != ifaceSig.CallConv() {
		return false
	}
	for i := range ifaceSig.NumParams() {
		if !fnSig.Param(i + 1).Identical(ifaceSig.Param(i)) {
			return false
		}
	}
	for i := range ifaceSig.NumResults() {
		if !fnSig.Result(i).Identical(ifaceSig.Result(i)) {
			return false
		}
	}
	return true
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
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: 1, Data: bitmap,
		})
	}

	var eqSym, hashSym string
	if isComparable(t) && (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Kind() == goir.TypeVector || t.Name() != "") {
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

	data := make([]byte, e.rttiHdrSize)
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
	e.addGlobalIfNew(lir.Global{
		Sym: sym, TypeID: e.rttiHdrT, Linkage: lir.LinkOnceODR,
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
		if m.sig != 0 && uint64(m.sig) < uint64(e.pkg.NumTypes()) {
			relocs = append(relocs, lir.Reloc{Offset: base + ws, Sym: e.typeSym(e.pkg.Type(m.sig)), Kind: lir.RelocAbsPtr})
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
			lir.Reloc{Offset: base + ws, Sym: e.typeSym(t.MethodSig(i)), Kind: lir.RelocAbsPtr},
		)
	}
	e.addGlobalIfNew(lir.Global{
		Sym: imSym, TypeID: e.cgu.AddArrayType(e.imethodT, int64(n)),
		Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return imSym
}

func addNoUnwindCall(blk *lir.Block, resT lir.TypeID, sym string, args ...lir.ValueID) lir.ValueID {
	v := blk.AddValue(lir.OpCall, resT, 0, sym, args...)
	v.AddFlags(lir.FlagNoUnwind)
	return v.ID
}

// synthesizeEq emits a deterministic by-address equality helper `func(a, b ptr) i1`.
// Operands are passed by PhysPtr so >64B structs/arrays pass VerifyAggregateLimit(64).
func (e *emitter) synthesizeEq(t goir.Type) string {
	sym := e.eqSym(t)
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
		Sig:     lir.FuncSig{CallConv: e.callConv, Params: []lir.ParamSpec{roPtr, roPtr}, Results: []lir.TypeID{e.i1T}},
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: lir.AttrNoUnwind,
	})
	b0 := fn.NewBlock()
	pa := b0.AddValue(lir.OpParam, e.ptrT, 0, "a").ID
	pb := b0.AddValue(lir.OpParam, e.ptrT, 1, "b").ID

	if t.Size() == 0 {
		b0.Set(lir.BlockRet, []lir.ValueID{b0.AddValue(lir.OpConstInt, e.i1T, 1, "").ID}, nil)
		return sym
	}
	if isRegularMemory(t) {
		sz := b0.AddValue(lir.OpConstInt, e.wordT, t.Size(), "").ID
		b0.Set(lir.BlockRet, []lir.ValueID{addNoUnwindCall(b0, e.i1T, "runtime.memequal", pa, pb, sz)}, nil)
		return sym
	}

	switch t.Kind() {
	case goir.TypeStruct:
		var bFalse *lir.Block
		cur := b0
		for i := range t.NumFields() {
			f, ft := t.Field(i), t.FieldType(i)
			if f.Name == "_" || ft.Size() == 0 {
				continue
			}
			if bFalse == nil {
				bFalse = fn.NewBlock()
				bFalse.Set(lir.BlockRet, []lir.ValueID{bFalse.AddValue(lir.OpConstInt, e.i1T, 0, "").ID}, nil)
			}
			fa := cur.AddValue(lir.OpFieldPtr, e.ptrT, f.Offset, "", pa).ID
			fb := cur.AddValue(lir.OpFieldPtr, e.ptrT, f.Offset, "", pb).ID
			next := fn.NewBlock()
			cur.Set(lir.BlockIf, []lir.ValueID{e.emitValueEq(cur, ft, fa, fb)}, []lir.BlockID{next.BlockID(), bFalse.BlockID()})
			cur = next
		}
		cur.Set(lir.BlockRet, []lir.ValueID{cur.AddValue(lir.OpConstInt, e.i1T, 1, "").ID}, nil)

	case goir.TypeArray, goir.TypeVector:
		elem := t.Elem()
		bLoop, bBody, bNext, bTrue, bFalse := fn.NewBlock(), fn.NewBlock(), fn.NewBlock(), fn.NewBlock(), fn.NewBlock()
		zero := b0.AddValue(lir.OpConstInt, e.wordT, 0, "").ID
		limit := b0.AddValue(lir.OpConstInt, e.wordT, t.ArrayLen(), "").ID
		one := b0.AddValue(lir.OpConstInt, e.wordT, 1, "").ID
		b0.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})

		idxPhi := bLoop.AddValue(lir.OpPhi, e.wordT, 0, "")
		cond := bLoop.AddValue(lir.OpICmp, e.i1T, lir.ICmpSLT, "", idxPhi.ID, limit).ID
		bLoop.Set(lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{bBody.BlockID(), bTrue.BlockID()})

		ea := bBody.AddValue(lir.OpGEP, e.ptrT, elem.Size(), "", pa, idxPhi.ID).ID
		eb := bBody.AddValue(lir.OpGEP, e.ptrT, elem.Size(), "", pb, idxPhi.ID).ID
		bBody.Set(lir.BlockIf, []lir.ValueID{e.emitValueEq(bBody, elem, ea, eb)}, []lir.BlockID{bNext.BlockID(), bFalse.BlockID()})

		nextIdx := bNext.AddValue(lir.OpIAdd, e.wordT, 0, "", idxPhi.ID, one).ID
		bNext.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})
		idxPhi.SetArgs(zero, nextIdx)

		bTrue.Set(lir.BlockRet, []lir.ValueID{bTrue.AddValue(lir.OpConstInt, e.i1T, 1, "").ID}, nil)
		bFalse.Set(lir.BlockRet, []lir.ValueID{bFalse.AddValue(lir.OpConstInt, e.i1T, 0, "").ID}, nil)

	default:
		b0.Set(lir.BlockRet, []lir.ValueID{e.emitValueEq(b0, t, pa, pb)}, nil)
	}
	return sym
}

func (e *emitter) ensureChildHelpers(t goir.Type, eq bool) {
	visit := func(ct goir.Type) {
		if (ct.Kind() == goir.TypeStruct || ct.Kind() == goir.TypeArray || ct.Kind() == goir.TypeVector) && !isRegularMemory(ct) {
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
	case goir.TypeArray, goir.TypeVector:
		visit(t.Elem())
	}
}

func (e *emitter) emitValueEq(blk *lir.Block, t goir.Type, pa, pb lir.ValueID) lir.ValueID {
	switch t.Kind() {
	case goir.TypeFloat32, goir.TypeFloat64:
		ft, align := e.f32T, int64(4)
		if t.Kind() == goir.TypeFloat64 {
			ft, align = e.f64T, e.wordSize
		}
		va := blk.AddValue(lir.OpLoad, ft, align, "", pa).ID
		vb := blk.AddValue(lir.OpLoad, ft, align, "", pb).ID
		return blk.AddValue(lir.OpFCmp, e.i1T, lir.FCmpOEQ, "", va, vb).ID
	case goir.TypeComplex64, goir.TypeComplex128:
		ft, align, step := e.f32T, int64(4), int64(4)
		if t.Kind() == goir.TypeComplex128 {
			ft, align, step = e.f64T, e.wordSize, 8
		}
		eqR := blk.AddValue(lir.OpFCmp, e.i1T, lir.FCmpOEQ, "",
			blk.AddValue(lir.OpLoad, ft, align, "", pa).ID,
			blk.AddValue(lir.OpLoad, ft, align, "", pb).ID).ID
		eqI := blk.AddValue(lir.OpFCmp, e.i1T, lir.FCmpOEQ, "",
			blk.AddValue(lir.OpLoad, ft, align, "", blk.AddValue(lir.OpFieldPtr, e.ptrT, step, "", pa).ID).ID,
			blk.AddValue(lir.OpLoad, ft, align, "", blk.AddValue(lir.OpFieldPtr, e.ptrT, step, "", pb).ID).ID).ID
		return blk.AddValue(lir.OpAnd, e.i1T, 0, "", eqR, eqI).ID
	case goir.TypeString:
		return addNoUnwindCall(blk, e.i1T, "runtime.strequal", pa, pb)
	case goir.TypeInterface:
		helper := "runtime.interequal"
		if t.IsEmptyInterface() {
			helper = "runtime.nilinterequal"
		}
		return addNoUnwindCall(blk, e.i1T, helper, pa, pb)
	case goir.TypeStruct, goir.TypeArray, goir.TypeVector:
		if isRegularMemory(t) {
			sz := blk.AddValue(lir.OpConstInt, e.wordT, t.Size(), "").ID
			return addNoUnwindCall(blk, e.i1T, "runtime.memequal", pa, pb, sz)
		}
		return addNoUnwindCall(blk, e.i1T, e.eqSym(t), pa, pb)
	default:
		pt := e.scalarPhysType(t)
		align := max(t.Align(), 1)
		return blk.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "",
			blk.AddValue(lir.OpLoad, pt, align, "", pa).ID,
			blk.AddValue(lir.OpLoad, pt, align, "", pb).ID).ID
	}
}

// synthesizeHash emits a deterministic by-address hash helper `func(p ptr, seed word) word`.
func (e *emitter) synthesizeHash(t goir.Type) string {
	sym := e.hashSym(t)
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
			CallConv: e.callConv,
			Params:   []lir.ParamSpec{{TypeID: e.ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly}, {TypeID: e.wordT}},
			Results:  []lir.TypeID{e.wordT},
		},
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: lir.AttrNoUnwind,
	})
	b0 := fn.NewBlock()
	p := b0.AddValue(lir.OpParam, e.ptrT, 0, "p").ID
	seed := b0.AddValue(lir.OpParam, e.wordT, 1, "seed").ID

	if t.Size() == 0 {
		b0.Set(lir.BlockRet, []lir.ValueID{seed}, nil)
		return sym
	}
	if isRegularMemory(t) {
		sz := b0.AddValue(lir.OpConstInt, e.wordT, t.Size(), "").ID
		b0.Set(lir.BlockRet, []lir.ValueID{addNoUnwindCall(b0, e.wordT, "runtime.memhash", p, seed, sz)}, nil)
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
			h = e.emitValueHash(b0, ft, b0.AddValue(lir.OpFieldPtr, e.ptrT, f.Offset, "", p).ID, h)
		}
		b0.Set(lir.BlockRet, []lir.ValueID{h}, nil)

	case goir.TypeArray, goir.TypeVector:
		elem := t.Elem()
		bLoop, bBody, bDone := fn.NewBlock(), fn.NewBlock(), fn.NewBlock()
		zero := b0.AddValue(lir.OpConstInt, e.wordT, 0, "").ID
		limit := b0.AddValue(lir.OpConstInt, e.wordT, t.ArrayLen(), "").ID
		one := b0.AddValue(lir.OpConstInt, e.wordT, 1, "").ID
		b0.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})

		idxPhi := bLoop.AddValue(lir.OpPhi, e.wordT, 0, "")
		hPhi := bLoop.AddValue(lir.OpPhi, e.wordT, 0, "")
		cond := bLoop.AddValue(lir.OpICmp, e.i1T, lir.ICmpSLT, "", idxPhi.ID, limit).ID
		bLoop.Set(lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{bBody.BlockID(), bDone.BlockID()})

		ep := bBody.AddValue(lir.OpGEP, e.ptrT, elem.Size(), "", p, idxPhi.ID).ID
		nextH := e.emitValueHash(bBody, elem, ep, hPhi.ID)
		nextIdx := bBody.AddValue(lir.OpIAdd, e.wordT, 0, "", idxPhi.ID, one).ID
		bBody.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})
		idxPhi.SetArgs(zero, nextIdx)
		hPhi.SetArgs(seed, nextH)

		bDone.Set(lir.BlockRet, []lir.ValueID{hPhi.ID}, nil)

	default:
		b0.Set(lir.BlockRet, []lir.ValueID{e.emitValueHash(b0, t, p, seed)}, nil)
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

func (e *emitter) emitValueHash(blk *lir.Block, t goir.Type, p, h lir.ValueID) lir.ValueID {
	if helper, ok := hashHelperByKind[t.Kind()]; ok {
		return addNoUnwindCall(blk, e.wordT, helper, p, h)
	}
	if t.Kind() == goir.TypeInterface {
		helper := "runtime.interhash"
		if t.IsEmptyInterface() {
			helper = "runtime.nilinterhash"
		}
		return addNoUnwindCall(blk, e.wordT, helper, p, h)
	}
	if (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Kind() == goir.TypeVector) && !isRegularMemory(t) {
		return addNoUnwindCall(blk, e.wordT, e.hashSym(t), p, h)
	}
	sz := blk.AddValue(lir.OpConstInt, e.wordT, t.Size(), "").ID
	return addNoUnwindCall(blk, e.wordT, "runtime.memhash", p, h, sz)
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

type indexedConcrete struct {
	typ     goir.Type
	key     string
	typeSym string
	hash    uint32
	methods map[string]concreteMethod // keyed by methodKey(name, pkgPath)
}

func (e *emitter) matchInterfaceMethods(iface goir.Type, ic *indexedConcrete) []string {
	n := iface.NumMethods()
	if len(ic.methods) < n {
		return nil
	}
	matched := make([]string, 0, n)
	for mi := range n {
		m := iface.Method(mi)
		mPkg := m.PkgPath
		if mPkg == "" {
			mPkg = e.pkg.PkgPath()
		}
		cm, ok := ic.methods[methodKey(m.Name, mPkg)]
		if !ok || cm.sig == 0 || uint64(cm.sig) >= uint64(e.pkg.NumTypes()) {
			return nil
		}
		if !methodSigMatches(e.pkg.Type(cm.sig), iface.MethodSig(mi)) {
			return nil
		}
		matched = append(matched, cm.sym)
	}
	return matched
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

	// Pre-index all emitted non-empty interfaces and method-bearing concrete types
	// once outside the O(I x C) matching loop.
	var ifaces []goir.Type
	var concretes []*indexedConcrete
	concreteByRecv := make(map[string]*indexedConcrete)
	ifacesBySlot := make(map[string][]goir.Type)

	addSlotIface := func(slot string, iface goir.Type) {
		if slot == "" {
			return
		}
		for _, existing := range ifacesBySlot[slot] {
			if existing.ID() == iface.ID() {
				return
			}
		}
		ifacesBySlot[slot] = append(ifacesBySlot[slot], iface)
	}

	for _, t := range e.emittedTypes {
		if t.Kind() == goir.TypeInterface && t.NumMethods() > 0 {
			ifaces = append(ifaces, t)
			if name := t.Name(); name != "" {
				addSlotIface(name, t)
			}
			addSlotIface(e.typeDesc(t), t)
			for mi := range t.NumMethods() {
				m := t.Method(mi)
				if name := t.Name(); name != "" {
					addSlotIface(name+"."+m.Name, t)
					addSlotIface(fmt.Sprintf("%s.%s#%d", name, m.Name, mi), t)
				}
				addSlotIface(fmt.Sprintf("%s#%d", m.Name, mi), t)
			}
			continue
		}
		recvKey := typeMethodSetKey(t)
		if recvKey == "" {
			continue
		}
		cMethods := e.methodsByTy[recvKey]
		if len(cMethods) == 0 {
			continue
		}
		byKey := make(map[string]concreteMethod, len(cMethods))
		for _, cm := range cMethods {
			byKey[methodKey(cm.name, cm.pkgPath)] = cm
		}
		ic := &indexedConcrete{
			typ:     t,
			key:     e.typeKey(t),
			typeSym: e.typeSym(t),
			hash:    typeHash32(e.typeDesc(t)),
			methods: byKey,
		}
		concretes = append(concretes, ic)
		concreteByRecv[recvKey] = ic
	}

	// 1. Boxed implementations recorded by Stage 2 in pkg.Summary().BoxedImpls.
	// Resolve BOTH interface and concrete descriptors against emitted pkg types
	// so every RelocAbsPtr target is guaranteed to exist.
	if e.summary != nil && len(e.summary.BoxedImpls) > 0 {
		impls := slices.Clone(e.summary.BoxedImpls)
		slices.SortFunc(impls, func(a, b goir.IfaceImpl) int {
			return cmp.Or(cmp.Compare(a.SlotKey, b.SlotKey), cmp.Compare(a.ConcreteMethod, b.ConcreteMethod))
		})
		for _, impl := range slices.Compact(impls) {
			recv, _, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				continue
			}
			ic, ok := concreteByRecv[recv]
			if !ok {
				continue
			}
			for _, iface := range ifacesBySlot[impl.SlotKey] {
				matched := e.matchInterfaceMethods(iface, ic)
				if matched == nil || !slices.Contains(matched, impl.ConcreteMethod) {
					continue
				}
				addReq(itabReq{
					sym:         "rtti.itab." + e.typeKey(iface) + "." + ic.key,
					ifaceSym:    e.typeSym(iface),
					concreteSym: ic.typeSym,
					hash:        ic.hash,
					methods:     matched,
				})
			}
		}
	}

	// 2. Active OpMakeIface boxing sites in pkg functions (guarantees every
	// non-empty interface boxing site emits its exact itab even under
	// PruneMethodTables == true or when the concrete type is defined in an
	// imported dependency package).
	boxedMethodsByRecv := make(map[string]map[string]string)
	if e.summary != nil {
		for _, impl := range e.summary.BoxedImpls {
			recv, mname, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				continue
			}
			if boxedMethodsByRecv[recv] == nil {
				boxedMethodsByRecv[recv] = make(map[string]string)
			}
			boxedMethodsByRecv[recv][mname] = impl.ConcreteMethod
		}
	}
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() != goir.OpMakeIface {
					continue
				}
				dstT := v.Type()
				if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
					dstT = dstT.TupleElem(0)
				}
				if !dstT.Valid() || dstT.Kind() != goir.TypeInterface || dstT.NumMethods() == 0 {
					continue
				}
				var srcT goir.Type
				if v.AuxType() != 0 && uint64(v.AuxType()) < uint64(e.pkg.NumTypes()) {
					srcT = e.pkg.Type(v.AuxType())
				} else if v.NumArgs() >= 1 {
					srcT = v.Arg(0).Type()
				}
				if !srcT.Valid() || srcT.Kind() == goir.TypeInterface {
					continue
				}
				recvKey := typeMethodSetKey(srcT)
				var matched []string
				if ic, ok := concreteByRecv[recvKey]; ok {
					matched = e.matchInterfaceMethods(dstT, ic)
				}
				if matched == nil && recvKey != "" {
					cand := make([]string, 0, dstT.NumMethods())
					okAll := true
					for mi := range dstT.NumMethods() {
						m := dstT.Method(mi)
						sym := boxedMethodsByRecv[recvKey][m.Name]
						if sym == "" && strings.HasPrefix(recvKey, "*") {
							sym = boxedMethodsByRecv[recvKey[1:]][m.Name]
						}
						if sym == "" {
							if strings.HasPrefix(recvKey, "*") {
								sym = "(" + recvKey + ")." + m.Name
							} else {
								sym = recvKey + "." + m.Name
							}
						}
						if sym == "" {
							okAll = false
							break
						}
						cand = append(cand, sym)
					}
					if okAll {
						matched = cand
					}
				}
				if matched != nil {
					addReq(itabReq{
						sym:         "rtti.itab." + e.typeKey(dstT) + "." + e.typeKey(srcT),
						ifaceSym:    e.typeSym(dstT),
						concreteSym: e.typeSym(srcT),
						hash:        typeHash32(e.typeDesc(srcT)),
						methods:     matched,
					})
				}
			}
		}
	}

	// 3. Full-table mode: matching (non-empty interface, concrete type) pairs in pkg.
	if !e.opts.PruneMethodTables {
		for _, iface := range ifaces {
			ifaceKey, ifaceSym := e.typeKey(iface), e.typeSym(iface)
			for _, ic := range concretes {
				if matched := e.matchInterfaceMethods(iface, ic); matched != nil {
					addReq(itabReq{
						sym:         "rtti.itab." + ifaceKey + "." + ic.key,
						ifaceSym:    ifaceSym,
						concreteSym: ic.typeSym,
						hash:        ic.hash,
						methods:     matched,
					})
				}
			}
		}
	}

	// Emit Go abi.ITab layout: { Inter (goPtr), Type (goPtr), Hash (i32), Fun ([N]goPtr) }.
	// Fun starts at alignUp(2*ws+4, ws): offset 24 on 64-bit (ws=8), offset 12 on ILP32 (ws=4).
	funOff := alignUp(2*ws+4, ws)
	for _, r := range reqs {
		nFun := int64(len(r.methods))
		itabSize := funOff + nFun*ws
		itabT := e.cgu.AddStructType(itabSize, ws, false,
			e.goPtrMemT, e.goPtrMemT, e.i32T, e.cgu.AddArrayType(e.goPtrMemT, nFun))
		data := make([]byte, itabSize)
		binary.LittleEndian.PutUint32(data[2*ws:2*ws+4], r.hash)
		relocs := make([]lir.Reloc, 0, 2+len(r.methods))
		relocs = append(relocs,
			lir.Reloc{Offset: 0, Sym: r.ifaceSym, Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: ws, Sym: r.concreteSym, Kind: lir.RelocAbsPtr},
		)
		for i, mSym := range r.methods {
			relocs = append(relocs, lir.Reloc{Offset: funOff + int64(i)*ws, Sym: mSym, Kind: lir.RelocAbsPtr})
		}
		e.addGlobalIfNew(lir.Global{
			Sym: r.sym, TypeID: itabT, Linkage: lir.LinkOnceODR,
			Const: true, Align: int32(ws), Data: data, Relocs: relocs,
		})
	}
}

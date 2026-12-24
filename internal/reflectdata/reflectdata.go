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
//   - Synthesized by-address Eq/Hash routines resolve to runtime overlay
//     implementations (memequal, strequal, interequal, nilinterequal, memhash,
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

	hasTypes                                                           bool
	voidT, i1T, i8T, i16T, i32T, i64T, f32T, f64T, ptrT, wordT         lir.TypeID
	goPtrMemT, rttiHdrT, mapRttiT, fieldEntryT, methodEntryT, imethodT lir.TypeID
	rttiHdrSize, mapRttiSize, fieldEntrySz, methodEntrySz, imethodSz   int64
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
	// Map RTTI descriptor extends rttiHdrT with direct Key and Elem RTTI pointers
	// (96 B on ws=8, 56 B on ws=4):
	//   [0..rttiHdrSize)                  rttiHdrT
	//   [rttiHdrSize..rttiHdrSize+ws)     Key  (*llgoRType)
	//   [rttiHdrSize+ws..rttiHdrSize+2*ws) Elem (*llgoRType)
	e.mapRttiSize = e.rttiHdrSize + 2*ws
	e.mapRttiT = e.cgu.AddStructType(
		e.mapRttiSize, ws, false,
		e.rttiHdrT, e.goPtrMemT, e.goPtrMemT,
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
			Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: 1, Data: raw,
		})
	}
	return sym
}

func (e *emitter) emitFuncVal(fnSym string) string {
	e.ensureTypes()
	sym := fnSym + "$fval"
	if !e.seenGlobals[sym] {
		e.addGlobalIfNew(lir.Global{
			Sym:     sym,
			TypeID:  e.goPtrMemT,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   int32(e.wordSize),
			Data:    make([]byte, e.wordSize),
			Relocs:  []lir.Reloc{{Offset: 0, Sym: fnSym, Kind: lir.RelocAbsPtr}},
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

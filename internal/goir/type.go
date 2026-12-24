package goir

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"go/token"
	"math"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

type TypeID uint32
type SymID uint32

// TypeKind enumerates Go-semantic types preserved through Stages 2-5.
type TypeKind uint8

const (
	TypeVoid  TypeKind = iota
	TypeMem            // Abstract SSA memory-state token (never valid as a Go data value)
	TypeTuple          // SSA-only multi-value result tuple (e.g. (r0, ..., rN-1, TypeMem))
	TypeBool
	TypeInt8
	TypeInt16
	TypeInt32
	TypeInt64
	TypeInt
	TypeUint8
	TypeUint16
	TypeUint32
	TypeUint64
	TypeUint
	TypeUintptr
	TypeFloat32
	TypeFloat64
	TypeComplex64
	TypeComplex128
	TypeUnsafePtr
	TypeString
	TypePointer
	TypeArray
	TypeSlice
	TypeStruct
	TypeMap
	TypeChan
	TypeInterface // Empty or non-empty (len(Methods) == 0 -> any)
	TypeFunc      // Go funcval OR native cdecl/stdcall fn ptr (via CallConv)
	TypeVector    // Hardware SIMD fixed vector (simd/archsimd)
)

var typeKindNames = [...]string{
	TypeVoid:       "void",
	TypeMem:        "mem",
	TypeTuple:      "tuple",
	TypeBool:       "bool",
	TypeInt8:       "int8",
	TypeInt16:      "int16",
	TypeInt32:      "int32",
	TypeInt64:      "int64",
	TypeInt:        "int",
	TypeUint8:      "uint8",
	TypeUint16:     "uint16",
	TypeUint32:     "uint32",
	TypeUint64:     "uint64",
	TypeUint:       "uint",
	TypeUintptr:    "uintptr",
	TypeFloat32:    "float32",
	TypeFloat64:    "float64",
	TypeComplex64:  "complex64",
	TypeComplex128: "complex128",
	TypeUnsafePtr:  "unsafe.Pointer",
	TypeString:     "string",
	TypePointer:    "ptr",
	TypeArray:      "array",
	TypeSlice:      "slice",
	TypeStruct:     "struct",
	TypeMap:        "map",
	TypeChan:       "chan",
	TypeInterface:  "interface",
	TypeFunc:       "func",
	TypeVector:     "vector",
}

func (k TypeKind) String() string {
	if int(k) < len(typeKindNames) && typeKindNames[k] != "" {
		return typeKindNames[k]
	}
	return fmt.Sprintf("TypeKind(%d)", k)
}

type FieldDesc struct {
	Name     string
	PkgPath  string // Declaring package path for unexported fields (defaults to Package.PkgPath())
	TypeID   TypeID
	Offset   int64 // Target-accurate byte offset (Go ABI or frontend HostLayout ABI)
	Embedded bool
	Tag      string
}

type MethodDesc struct {
	Name    string
	SigID   TypeID
	PkgPath string
}

type typeRecord struct {
	id         TypeID
	kind       TypeKind
	name       string // Canonical named type identity (for RTTI / devirtualize)
	size       int64  // Target byte size
	align      int64  // Target byte alignment
	hostLayout bool
	incomplete bool               // True between DeclareNamedType and Complete*Type
	callConv   directive.CallConv // Valid for TypeFunc (Go | Cdecl | Stdcall)
	variadic   bool
	hasPtrs    bool
	elemID     TypeID // Pointer / Array / Slice / Map value / Chan / Vector
	keyID      TypeID // Map key type
	arrayLen   int64  // Array or Vector lane count
	chanDir    uint8  // 1=Recv, 2=Send, 3=Both
	fields     []FieldDesc
	methods    []MethodDesc
	params     []TypeID
	results    []TypeID
	tupleElems []TypeID
}

// Type is an immutable, read-only value handle to one Go-semantic type entry
// inside a Package, addressed by (pkg, TypeID) so saved handles survive arena
// reallocation (such as between DeclareNamedType and Complete*Type).
type Type struct {
	pkg *Package
	id  TypeID
}

func (t Type) rec() *typeRecord             { return &t.pkg.types[t.id] }
func (t Type) Valid() bool                  { return t.pkg != nil && t.pkg.validTypeID(t.id) }
func (t Type) ID() TypeID                   { return t.id }
func (t Type) Kind() TypeKind               { return t.rec().kind }
func (t Type) Name() string                 { return t.rec().name }
func (t Type) Size() int64                  { return t.rec().size }
func (t Type) Align() int64                 { return t.rec().align }
func (t Type) ArrayLen() int64              { return t.rec().arrayLen }
func (t Type) ChanDir() uint8               { return t.rec().chanDir }
func (t Type) HasHostLayout() bool          { return t.rec().hostLayout }
func (t Type) CallConv() directive.CallConv { return t.rec().callConv }
func (t Type) IsNativeFunc() bool           { return t.rec().kind == TypeFunc && t.rec().callConv.IsNative() }
func (t Type) IsVariadic() bool             { return t.rec().variadic }
func (t Type) HasPointers() bool            { return t.rec().hasPtrs }
func (t Type) IsEmptyInterface() bool {
	return t.rec().kind == TypeInterface && len(t.rec().methods) == 0
}
func (t Type) IsMemory() bool            { return t.Valid() && t.rec().kind == TypeMem }
func (t Type) IsTuple() bool             { return t.Valid() && t.rec().kind == TypeTuple }
func (t Type) IsComplete() bool          { return t.Valid() && !t.rec().incomplete }
func (t Type) Identical(other Type) bool { return typesIdentical(t, other) }
func (t Type) Elem() Type                { return t.pkg.Type(t.rec().elemID) }
func (t Type) Key() Type                 { return t.pkg.Type(t.rec().keyID) }
func (t Type) NumFields() int            { return len(t.rec().fields) }
func (t Type) Field(i int) FieldDesc     { return t.rec().fields[i] }
func (t Type) FieldType(i int) Type      { return t.pkg.Type(t.rec().fields[i].TypeID) }
func (t Type) NumMethods() int           { return len(t.rec().methods) }
func (t Type) Method(i int) MethodDesc   { return t.rec().methods[i] }
func (t Type) MethodSig(i int) Type      { return t.pkg.Type(t.rec().methods[i].SigID) }
func (t Type) NumParams() int            { return len(t.rec().params) }
func (t Type) ParamID(i int) TypeID      { return t.rec().params[i] }
func (t Type) Param(i int) Type          { return t.pkg.Type(t.rec().params[i]) }
func (t Type) NumResults() int           { return len(t.rec().results) }
func (t Type) ResultID(i int) TypeID     { return t.rec().results[i] }
func (t Type) Result(i int) Type         { return t.pkg.Type(t.rec().results[i]) }
func (t Type) NumTupleElems() int        { return len(t.rec().tupleElems) }
func (t Type) TupleElemID(i int) TypeID  { return t.rec().tupleElems[i] }
func (t Type) TupleElem(i int) Type      { return t.pkg.Type(t.rec().tupleElems[i]) }

func (t Type) String() string {
	if !t.Valid() {
		return "<invalid>"
	}
	return t.format(0)
}

func (t Type) format(depth int) string {
	r := t.rec()
	if r.name != "" {
		return r.name
	}
	if depth > 4 {
		return r.kind.String()
	}
	switch r.kind {
	case TypePointer:
		return "*" + t.Elem().format(depth+1)
	case TypeSlice:
		return "[]" + t.Elem().format(depth+1)
	case TypeArray:
		return fmt.Sprintf("[%d]%s", r.arrayLen, t.Elem().format(depth+1))
	case TypeMap:
		return fmt.Sprintf("map[%s]%s", t.Key().format(depth+1), t.Elem().format(depth+1))
	case TypeChan:
		switch r.chanDir {
		case 1:
			return "<-chan " + t.Elem().format(depth+1)
		case 2:
			return "chan<- " + t.Elem().format(depth+1)
		default:
			return "chan " + t.Elem().format(depth+1)
		}
	case TypeTuple:
		parts := make([]string, len(r.tupleElems))
		for i := range r.tupleElems {
			parts[i] = t.TupleElem(i).format(depth + 1)
		}
		return "(" + strings.Join(parts, ",") + ")"
	case TypeInterface:
		if len(r.methods) == 0 {
			return "any"
		}
		return fmt.Sprintf("interface{%d methods}", len(r.methods))
	case TypeStruct:
		if len(r.fields) == 0 {
			return "struct{}"
		}
		return fmt.Sprintf("struct{%d fields}", len(r.fields))
	default:
		return r.kind.String()
	}
}

func isIntKind(k TypeKind) bool {
	switch k {
	case TypeInt8, TypeInt16, TypeInt32, TypeInt64, TypeInt,
		TypeUint8, TypeUint16, TypeUint32, TypeUint64, TypeUint, TypeUintptr:
		return true
	}
	return false
}

func isNillableKind(k TypeKind) bool {
	switch k {
	case TypeUnsafePtr, TypePointer, TypeSlice, TypeMap, TypeChan, TypeInterface, TypeFunc:
		return true
	}
	return false
}

func isNonDataKind(k TypeKind) bool {
	return k == TypeVoid || k == TypeMem || k == TypeTuple
}

// AddBasicType appends a primitive Go-semantic type entry to p with target-accurate
// Size, Align, and GC HasPointers metadata.
func (p *Package) AddBasicType(kind TypeKind) TypeID {
	p.requireMutable()
	ws, _ := p.layoutWidths()
	var size, align int64
	var hasPtrs bool
	switch kind {
	case TypeVoid:
		size, align = 0, 1
	case TypeBool, TypeInt8, TypeUint8:
		size, align = 1, 1
	case TypeInt16, TypeUint16:
		size, align = 2, 2
	case TypeInt32, TypeUint32, TypeFloat32:
		size, align = 4, 4
	case TypeInt64, TypeUint64, TypeFloat64:
		size, align = 8, ws
	case TypeComplex64:
		size, align = 8, 4
	case TypeComplex128:
		size, align = 16, ws
	case TypeInt, TypeUint, TypeUintptr:
		size, align = ws, ws
	case TypeUnsafePtr:
		size, align, hasPtrs = ws, ws, true
	case TypeString:
		size, align, hasPtrs = 2*ws, ws, true
	default:
		panic("goir: AddBasicType accepts only basic primitive TypeKinds")
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    kind,
		size:    size,
		align:   align,
		hasPtrs: hasPtrs,
	})
	return id
}

func (p *Package) validateDataTypeID(id TypeID, allowIncomplete bool, ctx string) {
	if !p.validTypeID(id) {
		panic("goir: " + ctx + " TypeID out of range")
	}
	r := &p.types[id]
	if r.incomplete {
		if !allowIncomplete {
			panic("goir: " + ctx + " references incomplete forward-declared TypeID")
		}
		return
	}
	if isNonDataKind(r.kind) {
		panic("goir: " + ctx + " cannot use TypeVoid, TypeMem, or TypeTuple")
	}
}

func (p *Package) internCallResultTuple(resultTypes []TypeID) TypeID {
	p.requireMutable()
	memTID := p.MemType()
	var stackKey [32]byte
	keyLen := 4 * (len(resultTypes) + 1)
	var keyBuf []byte
	if keyLen <= len(stackKey) {
		keyBuf = stackKey[:keyLen]
	} else {
		keyBuf = make([]byte, keyLen)
	}
	for i, rt := range resultTypes {
		binary.LittleEndian.PutUint32(keyBuf[4*i:], uint32(rt))
	}
	binary.LittleEndian.PutUint32(keyBuf[4*len(resultTypes):], uint32(memTID))
	if id, ok := p.tupleCache[string(keyBuf)]; ok {
		return id
	}
	elems := make([]TypeID, len(resultTypes)+1)
	copy(elems, resultTypes)
	elems[len(resultTypes)] = memTID
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:         id,
		kind:       TypeTuple,
		tupleElems: elems,
	})
	if p.tupleCache == nil {
		p.tupleCache = make(map[string]TypeID)
	}
	p.tupleCache[string(keyBuf)] = id
	return id
}

// AddArrayType appends [length]elem to p following Go/LLGo array layout rules.
func (p *Package) AddArrayType(elem TypeID, length int64) TypeID {
	p.requireMutable()
	if length < 0 {
		panic("goir: AddArrayType length must be non-negative")
	}
	p.validateDataTypeID(elem, false, "AddArrayType elem")
	et := &p.types[elem]
	align := max(et.align, 1)
	var size int64
	if length > 0 && et.size > 0 {
		if length > math.MaxInt64/et.size {
			panic("goir: array layout size overflow")
		}
		size = et.size * length
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:       id,
		kind:     TypeArray,
		size:     size,
		align:    align,
		arrayLen: length,
		hasPtrs:  length > 0 && et.hasPtrs,
		elemID:   elem,
	})
	return id
}

// AddPointerType appends *elem to p.
func (p *Package) AddPointerType(elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(elem, true, "AddPointerType")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypePointer,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
	})
	return id
}

// AddSliceType appends []elem to p.
func (p *Package) AddSliceType(elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(elem, true, "AddSliceType")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypeSlice,
		size:    3 * ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
	})
	return id
}

// AddMapType appends map[key]elem to p.
func (p *Package) AddMapType(key, elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(key, true, "AddMapType key")
	p.validateDataTypeID(elem, true, "AddMapType elem")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypeMap,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		keyID:   key,
		elemID:  elem,
	})
	return id
}

// AddChanType appends a channel type (dir: 1=Recv, 2=Send, 3=Both) to p.
func (p *Package) AddChanType(elem TypeID, dir uint8) TypeID {
	p.requireMutable()
	p.validateDataTypeID(elem, true, "AddChanType elem")
	if dir < 1 || dir > 3 {
		panic("goir: AddChanType dir must be 1 (Recv), 2 (Send), or 3 (Both)")
	}
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypeChan,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
		chanDir: dir,
	})
	return id
}

// normalizeIdentPkg applies Go's identifier package-identity rule: exported names
// are package-independent (""), while unexported names (including "_") carry their
// declaring package path (defaulting to defaultPkg when empty).
func normalizeIdentPkg(name, pkgPath, defaultPkg string) string {
	if token.IsExported(name) {
		return ""
	}
	if pkgPath != "" {
		return pkgPath
	}
	return defaultPkg
}

// sameGoIdent compares two Go identifiers (struct fields or interface methods)
// matching go/types.Identical.
func sameGoIdent(nameA, pkgA, nameB, pkgB string) bool {
	if nameA != nameB {
		return false
	}
	if token.IsExported(nameA) {
		return true
	}
	return pkgA == pkgB
}

func alignUpChecked(offset, align int64) int64 {
	if offset < 0 || align < 1 || offset > math.MaxInt64-(align-1) {
		panic("goir: struct layout size overflow")
	}
	return (offset + align - 1) &^ (align - 1)
}

// isSyncAtomicAlign64 matches cmd/compile/internal/types/size.go and
// go/types/sizes.go: empty struct `align64` in `sync/atomic` or
// `internal/runtime/atomic` carries 8-byte alignment on all architectures
// (including ILP32 targets such as 386 where int64 aligns to 4 bytes).
func isSyncAtomicAlign64(name, pkgPath string, numFields int) bool {
	if numFields != 0 {
		return false
	}
	if name == "sync/atomic.align64" || name == "internal/runtime/atomic.align64" {
		return true
	}
	return name == "align64" && (pkgPath == "sync/atomic" || pkgPath == "internal/runtime/atomic")
}

func (p *Package) buildStructRecord(id TypeID, name string, minAlign int64, fields []FieldDesc) typeRecord {
	if minAlign < 1 || minAlign&(minAlign-1) != 0 {
		panic("goir: struct minAlign must be a positive power of two")
	}
	cloned := slices.Clone(fields)
	var offset int64
	maxAlign := minAlign
	if isSyncAtomicAlign64(name, p.pkgPath, len(cloned)) {
		maxAlign = max(maxAlign, 8)
	}
	hasPtrs := false
	for i := range cloned {
		f := &cloned[i]
		p.validateDataTypeID(f.TypeID, false, "AddStructType field")
		if f.Name != "" {
			f.PkgPath = normalizeIdentPkg(f.Name, f.PkgPath, p.pkgPath)
		}
		ft := &p.types[f.TypeID]
		fa := max(ft.align, 1)
		maxAlign = max(maxAlign, fa)
		offset = alignUpChecked(offset, fa)
		f.Offset = offset
		if ft.size > math.MaxInt64-offset {
			panic("goir: struct layout size overflow")
		}
		offset += ft.size
		if i == len(cloned)-1 && ft.size == 0 && offset > 0 {
			if offset == math.MaxInt64 {
				panic("goir: struct layout trailing zero-sized field overflow")
			}
			offset++ // Keep a final zero-sized Go field inside the object.
		}
		if ft.hasPtrs {
			hasPtrs = true
		}
	}
	size := alignUpChecked(offset, maxAlign)
	return typeRecord{
		id:      id,
		kind:    TypeStruct,
		name:    name,
		size:    size,
		align:   maxAlign,
		hasPtrs: hasPtrs,
		fields:  cloned,
	}
}

func (p *Package) buildHostStructRecord(id TypeID, name string, size, align int64, fields []FieldDesc) typeRecord {
	if size < 0 {
		panic("goir: AddHostStructType size must be non-negative")
	}
	if align < 1 || align&(align-1) != 0 {
		panic("goir: AddHostStructType align must be a positive power of two")
	}
	if size%align != 0 {
		panic("goir: AddHostStructType size must be a multiple of align")
	}
	cloned := slices.Clone(fields)
	var prevEnd int64
	hasPtrs := false
	for i := range cloned {
		f := &cloned[i]
		p.validateDataTypeID(f.TypeID, false, "AddHostStructType field")
		if f.Name != "" {
			f.PkgPath = normalizeIdentPkg(f.Name, f.PkgPath, p.pkgPath)
		}
		ft := &p.types[f.TypeID]
		if f.Offset < 0 {
			panic("goir: AddHostStructType field offset must be non-negative")
		}
		if i > 0 && f.Offset < prevEnd {
			panic("goir: AddHostStructType field overlaps previous field")
		}
		if ft.size > math.MaxInt64-f.Offset || f.Offset+ft.size > size {
			panic("goir: AddHostStructType field exceeds struct size")
		}
		prevEnd = f.Offset + ft.size
		if ft.hasPtrs {
			hasPtrs = true
		}
	}
	return typeRecord{
		id:         id,
		kind:       TypeStruct,
		name:       name,
		size:       size,
		align:      align,
		hostLayout: true,
		hasPtrs:    hasPtrs,
		fields:     cloned,
	}
}

// AddStructType appends an ordinary Go struct type to p (computing Go-ABI field
// offsets, trailing zero-sized field padding, special `sync/atomic.align64` /
// `internal/runtime/atomic.align64` 8-byte alignment, size, align, field package
// identity, and GC HasPointers). For `structs.HostLayout` structs, use
// AddHostStructType; for frontend-specified special Go alignment constraints,
// use AddAlignedStructType.
func (p *Package) AddStructType(name string, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildStructRecord(id, name, 1, fields))
	return id
}

// AddAlignedStructType behaves like AddStructType while enforcing a frontend-
// provided minimum power-of-two Go ABI alignment (such as compiler-recognized
// alignment markers or aligned vector wrappers).
func (p *Package) AddAlignedStructType(name string, minAlign int64, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildStructRecord(id, name, minAlign, fields))
	return id
}

// AddHostStructType appends a `structs.HostLayout` struct type preserving the
// frontend-computed target Size, Align, and per-field FieldDesc.Offset verbatim.
func (p *Package) AddHostStructType(name string, size, align int64, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildHostStructRecord(id, name, size, align, fields))
	return id
}

func (p *Package) buildInterfaceRecord(id TypeID, name string, methods []MethodDesc) typeRecord {
	ws, _ := p.layoutWidths()
	cloned := slices.Clone(methods)
	for i := range cloned {
		m := &cloned[i]
		if m.Name == "" {
			panic("goir: interface method requires non-empty Name")
		}
		if !p.validTypeID(m.SigID) || p.types[m.SigID].kind != TypeFunc || p.types[m.SigID].incomplete {
			panic("goir: interface method SigID must be a valid complete TypeFunc")
		}
		m.PkgPath = normalizeIdentPkg(m.Name, m.PkgPath, p.pkgPath)
	}
	slices.SortFunc(cloned, func(a, b MethodDesc) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.PkgPath, b.PkgPath)
	})
	for i := 1; i < len(cloned); i++ {
		if sameGoIdent(cloned[i].Name, cloned[i].PkgPath, cloned[i-1].Name, cloned[i-1].PkgPath) {
			panic("goir: duplicate method in interface type")
		}
	}
	return typeRecord{
		id:      id,
		kind:    TypeInterface,
		name:    name,
		size:    2 * ws,
		align:   ws,
		hasPtrs: true,
		methods: cloned,
	}
}

// AddInterfaceType appends an interface type to p with canonically sorted methods.
func (p *Package) AddInterfaceType(name string, methods []MethodDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildInterfaceRecord(id, name, methods))
	return id
}

func (p *Package) buildFuncRecord(id TypeID, name string, params, results []TypeID, cc directive.CallConv, variadic bool) typeRecord {
	for _, pid := range params {
		p.validateDataTypeID(pid, true, "AddFuncType param")
	}
	for _, rid := range results {
		p.validateDataTypeID(rid, true, "AddFuncType result")
	}
	ws, as := p.layoutWidths()
	var size, align int64
	var hasPtrs bool
	switch cc {
	case directive.CallConvGo:
		if variadic {
			if len(params) == 0 || p.types[params[len(params)-1]].kind != TypeSlice {
				panic("goir: Go variadic TypeFunc requires final parameter to be a TypeSlice ([]T)")
			}
		}
		// A Go function value in memory is a single pointer-storage word (*runtime.funcval),
		// matching official Go (unsafe.Sizeof(func()) == ws) and llgo2. Calls may still
		// split code pointer and closure env into two SSA values during lowering.
		size, align, hasPtrs = ws, ws, true
	case directive.CallConvCdecl:
		size, align, hasPtrs = as, as, false
	case directive.CallConvStdcall:
		if variadic {
			panic("goir: stdcall TypeFunc cannot be variadic")
		}
		size, align, hasPtrs = as, as, false
	default:
		panic("goir: unsupported CallConv in AddFuncType")
	}
	return typeRecord{
		id:       id,
		kind:     TypeFunc,
		name:     name,
		size:     size,
		align:    align,
		callConv: cc,
		variadic: variadic,
		hasPtrs:  hasPtrs,
		params:   slices.Clone(params),
		results:  slices.Clone(results),
	}
}

// AddFuncType appends a new TypeFunc signature entry exclusively to p.
// Go variadic functions declare their final parameter as TypeSlice ([]T).
func (p *Package) AddFuncType(params, results []TypeID, cc directive.CallConv, variadic bool) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildFuncRecord(id, "", params, results, cc, variadic))
	return id
}

// DeclareNamedType reserves an incomplete named TypeID for recursive types
// completed via CompleteFuncType / CompleteStructType / CompleteHostStructType / CompleteInterfaceType.
func (p *Package) DeclareNamedType(name string) TypeID {
	p.requireMutable()
	if name == "" {
		panic("goir: DeclareNamedType requires a non-empty canonical type name")
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:         id,
		name:       name,
		incomplete: true,
	})
	return id
}

// declareAnonType reserves an incomplete unnamed TypeID for anonymous aggregate
// types reached through a cycle-breaking indirection during Stage 2 lowering.
func (p *Package) declareAnonType() TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:         id,
		incomplete: true,
	})
	return id
}

func (p *Package) requireIncompleteNamed(id TypeID) string {
	p.requireMutable()
	if !p.validTypeID(id) || !p.types[id].incomplete {
		panic("goir: Complete*Type requires an incomplete TypeID created by DeclareNamedType")
	}
	return p.types[id].name
}

func (p *Package) CompleteBasicType(id TypeID, kind TypeKind) {
	name := p.requireIncompleteNamed(id)
	ws, _ := p.layoutWidths()
	var size, align int64
	var hasPtrs bool
	switch kind {
	case TypeVoid:
		size, align = 0, 1
	case TypeBool, TypeInt8, TypeUint8:
		size, align = 1, 1
	case TypeInt16, TypeUint16:
		size, align = 2, 2
	case TypeInt32, TypeUint32, TypeFloat32:
		size, align = 4, 4
	case TypeInt64, TypeUint64, TypeFloat64:
		size, align = 8, ws
	case TypeComplex64:
		size, align = 8, 4
	case TypeComplex128:
		size, align = 16, ws
	case TypeInt, TypeUint, TypeUintptr:
		size, align = ws, ws
	case TypeUnsafePtr:
		size, align, hasPtrs = ws, ws, true
	case TypeString:
		size, align, hasPtrs = 2*ws, ws, true
	default:
		panic("goir: CompleteBasicType accepts only basic primitive TypeKinds")
	}
	p.types[id] = typeRecord{
		id:      id,
		kind:    kind,
		name:    name,
		size:    size,
		align:   align,
		hasPtrs: hasPtrs,
	}
}

func (p *Package) CompletePointerType(id TypeID, elem TypeID) {
	name := p.requireIncompleteNamed(id)
	p.validateDataTypeID(elem, true, "CompletePointerType")
	ws, _ := p.layoutWidths()
	p.types[id] = typeRecord{
		id:      id,
		kind:    TypePointer,
		name:    name,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
	}
}

func (p *Package) CompleteSliceType(id TypeID, elem TypeID) {
	name := p.requireIncompleteNamed(id)
	p.validateDataTypeID(elem, true, "CompleteSliceType")
	ws, _ := p.layoutWidths()
	p.types[id] = typeRecord{
		id:      id,
		kind:    TypeSlice,
		name:    name,
		size:    3 * ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
	}
}

func (p *Package) CompleteArrayType(id TypeID, elem TypeID, length int64) {
	name := p.requireIncompleteNamed(id)
	if length < 0 {
		panic("goir: CompleteArrayType length must be non-negative")
	}
	p.validateDataTypeID(elem, false, "CompleteArrayType elem")
	et := &p.types[elem]
	align := max(et.align, 1)
	var size int64
	if length > 0 && et.size > 0 {
		if length > math.MaxInt64/et.size {
			panic("goir: array layout size overflow")
		}
		size = et.size * length
	}
	p.types[id] = typeRecord{
		id:       id,
		kind:     TypeArray,
		name:     name,
		size:     size,
		align:    align,
		arrayLen: length,
		hasPtrs:  length > 0 && et.hasPtrs,
		elemID:   elem,
	}
}

func (p *Package) CompleteMapType(id TypeID, key, elem TypeID) {
	name := p.requireIncompleteNamed(id)
	p.validateDataTypeID(key, true, "CompleteMapType key")
	p.validateDataTypeID(elem, true, "CompleteMapType elem")
	ws, _ := p.layoutWidths()
	p.types[id] = typeRecord{
		id:      id,
		kind:    TypeMap,
		name:    name,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		keyID:   key,
		elemID:  elem,
	}
}

func (p *Package) CompleteChanType(id TypeID, elem TypeID, dir uint8) {
	name := p.requireIncompleteNamed(id)
	p.validateDataTypeID(elem, true, "CompleteChanType elem")
	if dir < 1 || dir > 3 {
		panic("goir: CompleteChanType dir must be 1 (Recv), 2 (Send), or 3 (Both)")
	}
	ws, _ := p.layoutWidths()
	p.types[id] = typeRecord{
		id:      id,
		kind:    TypeChan,
		name:    name,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
		chanDir: dir,
	}
}

func (p *Package) CompleteFuncType(id TypeID, params, results []TypeID, cc directive.CallConv, variadic bool) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildFuncRecord(id, name, params, results, cc, variadic)
}

func (p *Package) CompleteStructType(id TypeID, fields []FieldDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildStructRecord(id, name, 1, fields)
}

func (p *Package) CompleteAlignedStructType(id TypeID, minAlign int64, fields []FieldDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildStructRecord(id, name, minAlign, fields)
}

func (p *Package) CompleteHostStructType(id TypeID, size, align int64, fields []FieldDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildHostStructRecord(id, name, size, align, fields)
}

func (p *Package) CompleteInterfaceType(id TypeID, methods []MethodDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildInterfaceRecord(id, name, methods)
}

type typePairKey struct {
	aPkg *Package
	aID  TypeID
	bPkg *Package
	bID  TypeID
}

func typesIdentical(a, b Type) bool {
	return typesIdenticalSeen(a, b, nil)
}

func typesIdenticalSeen(a, b Type, seen map[typePairKey]bool) bool {
	if !a.Valid() || !b.Valid() {
		return !a.Valid() && !b.Valid()
	}
	if a.id == b.id && (a.pkg == b.pkg || a.pkg.sharesPrefixAt(b.pkg, a.id)) {
		return true
	}
	ar, br := a.rec(), b.rec()
	if ar.incomplete || br.incomplete {
		return false
	}
	if ar.kind != br.kind || ar.size != br.size || ar.align != br.align ||
		ar.hostLayout != br.hostLayout || ar.callConv != br.callConv ||
		ar.variadic != br.variadic || ar.arrayLen != br.arrayLen ||
		ar.chanDir != br.chanDir || ar.name != br.name {
		return false
	}

	markVisited := func() bool {
		pair := typePairKey{aPkg: a.pkg, aID: a.id, bPkg: b.pkg, bID: b.id}
		if seen[pair] {
			return true
		}
		if seen == nil {
			seen = make(map[typePairKey]bool)
		}
		seen[pair] = true
		return false
	}

	switch ar.kind {
	case TypePointer, TypeArray, TypeSlice, TypeChan, TypeVector:
		if markVisited() {
			return true
		}
		return typesIdenticalSeen(a.Elem(), b.Elem(), seen)
	case TypeMap:
		if markVisited() {
			return true
		}
		return typesIdenticalSeen(a.Key(), b.Key(), seen) && typesIdenticalSeen(a.Elem(), b.Elem(), seen)
	case TypeStruct:
		if markVisited() {
			return true
		}
		if len(ar.fields) != len(br.fields) {
			return false
		}
		for i := range ar.fields {
			af, bf := ar.fields[i], br.fields[i]
			if !sameGoIdent(af.Name, af.PkgPath, bf.Name, bf.PkgPath) ||
				af.Offset != bf.Offset || af.Embedded != bf.Embedded || af.Tag != bf.Tag ||
				!typesIdenticalSeen(a.FieldType(i), b.FieldType(i), seen) {
				return false
			}
		}
	case TypeInterface:
		if markVisited() {
			return true
		}
		if len(ar.methods) != len(br.methods) {
			return false
		}
		for i := range ar.methods {
			am, bm := ar.methods[i], br.methods[i]
			if !sameGoIdent(am.Name, am.PkgPath, bm.Name, bm.PkgPath) ||
				!typesIdenticalSeen(a.MethodSig(i), b.MethodSig(i), seen) {
				return false
			}
		}
	case TypeTuple:
		if markVisited() {
			return true
		}
		if len(ar.tupleElems) != len(br.tupleElems) {
			return false
		}
		for i := range ar.tupleElems {
			if !typesIdenticalSeen(a.TupleElem(i), b.TupleElem(i), seen) {
				return false
			}
		}
	case TypeFunc:
		if markVisited() {
			return true
		}
		if len(ar.params) != len(br.params) || len(ar.results) != len(br.results) {
			return false
		}
		for i := range ar.params {
			if !typesIdenticalSeen(a.Param(i), b.Param(i), seen) {
				return false
			}
		}
		for i := range ar.results {
			if !typesIdenticalSeen(a.Result(i), b.Result(i), seen) {
				return false
			}
		}
	}
	return true
}

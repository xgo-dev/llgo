package goir

import (
	"cmp"
	"fmt"
	"go/token"
	"math"
	"slices"

	"github.com/xgo-dev/llgo/directive"
)

// MarkTypeNotInHeap marks a mutable type entry as not-in-heap (internal/runtime/sys.NotInHeap
// / runtime/cgo.Incomplete). Must be called before AddPointerType/AddSliceType referencing id
// so incoming *T pointers immediately observe elem.IsNotInHeap() == true and set HasPointers() == false.
func (p *Package) MarkTypeNotInHeap(id TypeID) {
	p.requireMutable()
	if !p.validTypeID(id) {
		panic("goir: MarkTypeNotInHeap TypeID out of range")
	}
	p.types[id].notInHeap = true
}

// HasAnyPointer reports whether values of type t can carry any Go memory
// address, including pointers or slices targeting NotInHeap types. Unlike
// HasPointers() (which reports GC-scannable heap pointers for write barriers,
// shadow stacks, $gcRoots, and RTTI PtrBytes), HasAnyPointer() is used by
// escape, alias, coroutine dstack, and mutation analyses so stack-allocated
// NotInHeap addresses are never misclassified as pointer-free scalars.
func (t Type) HasAnyPointer() bool {
	return t.Valid() && t.rec().hasAnyPtr
}

// CompletePointerType completes a forward-declared named pointer type.
func (p *Package) CompletePointerType(id TypeID, elem TypeID) {
	name, _ := p.requireIncompleteNamed(id)
	p.validateDataTypeID(elem, true, "CompletePointerType")
	ws, _ := p.layoutWidths()
	p.types[id] = typeRecord{
		id:        id,
		kind:      TypePointer,
		name:      name,
		size:      ws,
		align:     p.ptrAlign(),
		hasPtrs:   !p.types[elem].notInHeap,
		hasAnyPtr: true,
		elemID:    elem,
	}
}

// CompleteSliceType completes a forward-declared named slice type.
func (p *Package) CompleteSliceType(id TypeID, elem TypeID) {
	name, _ := p.requireIncompleteNamed(id)
	p.validateDataTypeID(elem, true, "CompleteSliceType")
	ws, _ := p.layoutWidths()
	p.types[id] = typeRecord{
		id:        id,
		kind:      TypeSlice,
		name:      name,
		size:      3 * ws,
		align:     p.ptrAlign(),
		hasPtrs:   !p.types[elem].notInHeap,
		hasAnyPtr: true,
		elemID:    elem,
	}
}

// AddPointerType appends *elem to p.
func (p *Package) AddPointerType(elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(elem, true, "AddPointerType")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:        id,
		kind:      TypePointer,
		size:      ws,
		align:     p.ptrAlign(),
		hasPtrs:   !p.types[elem].notInHeap,
		hasAnyPtr: true,
		elemID:    elem,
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
		id:        id,
		kind:      TypeSlice,
		size:      3 * ws,
		align:     p.ptrAlign(),
		hasPtrs:   !p.types[elem].notInHeap,
		hasAnyPtr: true,
		elemID:    elem,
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
		id:        id,
		kind:      TypeMap,
		size:      ws,
		align:     p.ptrAlign(),
		hasPtrs:   true,
		hasAnyPtr: true,
		keyID:     key,
		elemID:    elem,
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
		id:        id,
		kind:      TypeChan,
		size:      ws,
		align:     p.ptrAlign(),
		hasPtrs:   true,
		hasAnyPtr: true,
		elemID:    elem,
		chanDir:   dir,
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

func (p *Package) buildStructRecord(id TypeID, name string, minAlign int64, fields []FieldDesc, initNotInHeap bool) typeRecord {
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
	hasAnyPtr := false
	notInHeap := initNotInHeap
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
		if ft.hasAnyPtr {
			hasAnyPtr = true
		}
		if ft.notInHeap {
			notInHeap = true
		}
	}
	size := alignUpChecked(offset, maxAlign)
	return typeRecord{
		id:        id,
		kind:      TypeStruct,
		name:      name,
		size:      size,
		align:     maxAlign,
		hasPtrs:   hasPtrs,
		hasAnyPtr: hasAnyPtr,
		notInHeap: notInHeap,
		fields:    cloned,
	}
}

// MultiResultLayout computes the canonical Go struct payload size and per-result
// byte offsets used by coroutine *retOut buffers for a function signature sig.
// Its alignment and trailing zero-sized field padding match buildStructRecord
// byte-for-byte (e.g. func() (int64, struct{}) -> totalSize=16, offsets=[0, 8]).
func MultiResultLayout(sig Type) (totalSize int64, offsets []int64) {
	if !sig.Valid() || sig.Kind() != TypeFunc {
		return 0, nil
	}
	nRes := sig.NumResults()
	if nRes == 0 {
		return 0, nil
	}
	if nRes == 1 {
		return sig.Result(0).Size(), []int64{0}
	}
	offsets = make([]int64, nRes)
	var offset int64
	var maxAlign int64 = 1
	for i := range nRes {
		rt := sig.Result(i)
		fa := max(rt.Align(), 1)
		maxAlign = max(maxAlign, fa)
		offset = alignUpChecked(offset, fa)
		offsets[i] = offset
		offset += rt.Size()
		if i == nRes-1 && rt.Size() == 0 && offset > 0 {
			offset++ // Match buildStructRecord trailing zero-sized field padding.
		}
	}
	return alignUpChecked(offset, maxAlign), offsets
}

func (p *Package) hostFieldSize(ft *typeRecord) int64 {
	if p.addrSize == 2 && (ft.kind == TypePointer || ft.kind == TypeUnsafePtr) {
		return p.addrSize
	}
	return ft.size
}

func (p *Package) buildHostStructRecord(id TypeID, name string, size, align int64, fields []FieldDesc, initNotInHeap bool) typeRecord {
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
	hasAnyPtr := false
	notInHeap := initNotInHeap
	for i := range cloned {
		f := &cloned[i]
		p.validateDataTypeID(f.TypeID, false, "AddHostStructType field")
		if f.Name != "" {
			f.PkgPath = normalizeIdentPkg(f.Name, f.PkgPath, p.pkgPath)
		}
		ft := &p.types[f.TypeID]
		fsz := p.hostFieldSize(ft)
		if f.Offset < 0 {
			panic("goir: AddHostStructType field offset must be non-negative")
		}
		if i > 0 && f.Offset < prevEnd {
			panic("goir: AddHostStructType field overlaps previous field")
		}
		if fsz > math.MaxInt64-f.Offset || f.Offset+fsz > size {
			panic("goir: AddHostStructType field exceeds struct size")
		}
		prevEnd = f.Offset + fsz
		if ft.hasPtrs {
			hasPtrs = true
		}
		if ft.hasAnyPtr {
			hasAnyPtr = true
		}
		if ft.notInHeap {
			notInHeap = true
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
		hasAnyPtr:  hasAnyPtr,
		notInHeap:  notInHeap,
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
	p.types = append(p.types, p.buildStructRecord(id, name, 1, fields, false))
	return id
}

// AddAlignedStructType behaves like AddStructType while enforcing a frontend-
// provided minimum power-of-two Go ABI alignment (such as compiler-recognized
// alignment markers or aligned vector wrappers).
func (p *Package) AddAlignedStructType(name string, minAlign int64, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildStructRecord(id, name, minAlign, fields, false))
	return id
}

// AddHostStructType appends a `structs.HostLayout` struct type preserving the
// frontend-computed target Size, Align, and per-field FieldDesc.Offset verbatim.
func (p *Package) AddHostStructType(name string, size, align int64, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildHostStructRecord(id, name, size, align, fields, false))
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
		id:        id,
		kind:      TypeInterface,
		name:      name,
		size:      2 * ws,
		align:     p.ptrAlign(),
		hasPtrs:   true,
		hasAnyPtr: true,
		methods:   cloned,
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
	if !cc.Valid() {
		panic("goir: unsupported CallConv in AddFuncType")
	}
	ws, as := p.layoutWidths()
	ma := p.maxAlign()
	var size, align int64
	var hasPtrs bool
	if !cc.IsNative() {
		if variadic {
			if len(params) == 0 || p.types[params[len(params)-1]].kind != TypeSlice {
				panic("goir: Go variadic TypeFunc requires final parameter to be a TypeSlice ([]T)")
			}
		}
		// A Go function value in memory is a single pointer-storage word (*runtime.funcval),
		// matching official Go (unsafe.Sizeof(func()) == ws) and llgo2. Calls may still
		// split code pointer and closure env into two SSA values during lowering.
		size, align, hasPtrs = ws, p.ptrAlign(), true
	} else {
		if variadic && !cc.AllowsVariadic() {
			panic(fmt.Sprintf("goir: %s TypeFunc cannot be variadic", cc))
		}
		size, align, hasPtrs = as, min(as, ma), false
	}
	return typeRecord{
		id:        id,
		kind:      TypeFunc,
		name:      name,
		size:      size,
		align:     align,
		callConv:  cc,
		variadic:  variadic,
		hasPtrs:   hasPtrs,
		hasAnyPtr: hasPtrs,
		params:    slices.Clone(params),
		results:   slices.Clone(results),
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

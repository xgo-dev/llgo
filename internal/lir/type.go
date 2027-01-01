// Package lir defines Layer 2 (backend-agnostic low-level physical SSA IR),
// the sole input contract accepted by Stage 7 codegen backends.
// It contains zero Go-semantic types, zero coroutine/defer ops, and zero
// upstream frontend/goir imports.
package lir

import (
	"fmt"
	"math"
)

func alignUpChecked(offset, align int64) (int64, bool) {
	if offset < 0 || align < 1 || align&(align-1) != 0 || offset > math.MaxInt64-(align-1) {
		return 0, false
	}
	return (offset + align - 1) &^ (align - 1), true
}

// fixedScalarWidth returns the mandatory storage byte width for fixed-width
// physical scalar kinds (alignment remains target-specific, e.g. 386 aligns
// PhysI64 to 4 bytes while its storage size is still 8 bytes).
func fixedScalarWidth(k PhysKind) (int64, bool) {
	switch k {
	case PhysI1, PhysI8:
		return 1, true
	case PhysI16:
		return 2, true
	case PhysI32, PhysF32:
		return 4, true
	case PhysI64, PhysF64:
		return 8, true
	default:
		return 0, false
	}
}

type TypeID uint32

// PhysKind enumerates strictly physical machine/LLVM-level types (zero Go types).
type PhysKind uint8

const (
	PhysVoid PhysKind = iota
	PhysI1
	PhysI8
	PhysI16
	PhysI32
	PhysI64
	PhysF32
	PhysF64
	PhysPtr    // Opaque physical pointer
	PhysVec    // Fixed-width SIMD vector <ArrayLen x Elem>
	PhysArray  // [ArrayLen x Elem]
	PhysStruct // Packed or aligned physical field layout
)

func (k PhysKind) String() string {
	switch k {
	case PhysVoid:
		return "void"
	case PhysI1:
		return "i1"
	case PhysI8:
		return "i8"
	case PhysI16:
		return "i16"
	case PhysI32:
		return "i32"
	case PhysI64:
		return "i64"
	case PhysF32:
		return "f32"
	case PhysF64:
		return "f64"
	case PhysPtr:
		return "ptr"
	case PhysVec:
		return "vec"
	case PhysArray:
		return "array"
	case PhysStruct:
		return "struct"
	default:
		return fmt.Sprintf("PhysKind(%d)", k)
	}
}

type physTypeRecord struct {
	id        TypeID
	kind      PhysKind
	size      int64
	align     int64
	elemID    TypeID
	arrayLen  int64
	fields    []TypeID
	padFields []bool // Optional; when non-empty, len == len(fields) and true marks artificial padding
	packed    bool
}

// PhysType is an immutable, read-only value handle to one physical type entry
// inside a CGU, addressed by (cgu, TypeID) so saved handles never go stale
// when the CGU's type arena grows.
type PhysType struct {
	cgu *CGU
	id  TypeID
}

func (t PhysType) rec() *physTypeRecord     { return &t.cgu.types[t.id] }
func (t PhysType) Valid() bool              { return t.cgu != nil && uint64(t.id) < uint64(len(t.cgu.types)) }
func (t PhysType) ID() TypeID               { return t.id }
func (t PhysType) Kind() PhysKind           { return t.rec().kind }
func (t PhysType) Size() int64              { return t.rec().size }
func (t PhysType) Align() int64             { return t.rec().align }
func (t PhysType) ArrayLen() int64          { return t.rec().arrayLen }
func (t PhysType) IsPacked() bool           { return t.rec().packed }
func (t PhysType) IsScalar() bool           { return t.rec().kind >= PhysI1 && t.rec().kind <= PhysPtr }
func (t PhysType) Elem() PhysType           { return t.cgu.Type(t.rec().elemID) }
func (t PhysType) NumFields() int           { return len(t.rec().fields) }
func (t PhysType) FieldID(i int) TypeID     { return t.rec().fields[i] }
func (t PhysType) FieldType(i int) PhysType { return t.cgu.Type(t.rec().fields[i]) }
func (t PhysType) IsPaddingField(i int) bool {
	pf := t.rec().padFields
	return i >= 0 && i < len(pf) && pf[i]
}
func (t PhysType) HasPaddingFields() bool { return len(t.rec().padFields) > 0 }

// LLVMNaturalAlign returns the ABI alignment that LLVM's DataLayout assigns to
// this physical type syntax (which ignores any Go-level over-alignment carried
// only on globals/allocas and sets packed struct alignment to 1).
func (t PhysType) LLVMNaturalAlign() int64 {
	if !t.Valid() {
		return 1
	}
	r := t.rec()
	switch r.kind {
	case PhysVoid:
		return 1
	case PhysArray:
		return t.Elem().LLVMNaturalAlign()
	case PhysStruct:
		if r.packed {
			return 1
		}
		var maxAl int64 = 1
		for _, fid := range r.fields {
			if fa := t.cgu.Type(fid).LLVMNaturalAlign(); fa > maxAl {
				maxAl = fa
			}
		}
		return maxAl
	case PhysI64, PhysF64:
		if t.cgu.LLVMI64Align > 0 {
			return t.cgu.LLVMI64Align
		}
		return max(r.align, 1)
	default:
		return max(r.align, 1)
	}
}

// FieldOffset returns the physical byte offset of field i inside a PhysStruct.
func (t PhysType) FieldOffset(i int) int64 {
	r := t.rec()
	if r.kind != PhysStruct || i < 0 || i >= len(r.fields) {
		return 0
	}
	var off int64
	for k := 0; k < i; k++ {
		ft := t.cgu.Type(r.fields[k])
		if !r.packed {
			al := ft.LLVMNaturalAlign()
			off = (off + al - 1) &^ (al - 1)
		}
		off += ft.Size()
	}
	if !r.packed {
		ft := t.cgu.Type(r.fields[i])
		al := ft.LLVMNaturalAlign()
		off = (off + al - 1) &^ (al - 1)
	}
	return off
}
func (t PhysType) String() string {
	if !t.Valid() {
		return "<invalid>"
	}
	return t.Kind().String()
}

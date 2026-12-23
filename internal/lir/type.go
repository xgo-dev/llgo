// Package lir defines Layer 2 (backend-agnostic low-level physical SSA IR),
// the sole input contract accepted by Stage 7 codegen backends.
// It contains zero Go-semantic types, zero coroutine/defer ops, and zero
// upstream frontend/goir imports.
package lir

import "fmt"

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
	id       TypeID
	kind     PhysKind
	size     int64
	align    int64
	elemID   TypeID
	arrayLen int64
	fields   []TypeID
	packed   bool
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
func (t PhysType) IsVector() bool           { return t.rec().kind == PhysVec }
func (t PhysType) IsAggregate() bool        { return t.rec().kind == PhysArray || t.rec().kind == PhysStruct }
func (t PhysType) Elem() PhysType           { return t.cgu.Type(t.rec().elemID) }
func (t PhysType) NumFields() int           { return len(t.rec().fields) }
func (t PhysType) FieldID(i int) TypeID     { return t.rec().fields[i] }
func (t PhysType) FieldType(i int) PhysType { return t.cgu.Type(t.rec().fields[i]) }
func (t PhysType) String() string {
	if !t.Valid() {
		return "<invalid>"
	}
	return t.Kind().String()
}

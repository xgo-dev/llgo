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

func alignUpTypeOffset(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

// LLVMNaturalAlign returns the ABI alignment that LLVM's DataLayout assigns to
// this physical type syntax (which ignores any Go-level over-alignment carried
// only on globals/allocas and sets packed struct alignment to 1). For targets
// whose LLVM DataLayout aligns 64-bit scalars wider than the recorded LIR
// alignment (RV32/Xtensa i64:64), the CGU's LLVMWideAlign is applied.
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
		al := max(r.align, 1)
		if wide := t.cgu.LLVMI64Align; wide > al {
			return wide
		}
		return al
	default:
		return max(r.align, 1)
	}
}

// LLVMAllocSize returns the allocation size LLVM gives this type under the
// CGU's target layout: structs are padded to their natural alignment, arrays
// repeat the element allocation size, and packed structs concatenate field
// allocation sizes. For scalar and other leaf types it is Size().
func (t PhysType) LLVMAllocSize() int64 {
	if !t.Valid() {
		return 0
	}
	if t.cgu.LLVMWideAlign() <= 0 {
		return t.Size()
	}
	r := t.rec()
	switch r.kind {
	case PhysArray:
		if r.arrayLen <= 0 {
			return 0
		}
		return r.arrayLen * t.Elem().LLVMAllocSize()
	case PhysStruct:
		if r.packed {
			var off int64
			for _, fid := range r.fields {
				off += t.cgu.Type(fid).LLVMAllocSize()
			}
			return off
		}
		var off, maxAl int64 = 0, 1
		for _, fid := range r.fields {
			ft := t.cgu.Type(fid)
			fa := ft.LLVMNaturalAlign()
			if fa > maxAl {
				maxAl = fa
			}
			off = alignUpTypeOffset(off, fa) + ft.LLVMAllocSize()
		}
		return alignUpTypeOffset(off, maxAl)
	default:
		return t.Size()
	}
}

// FieldOffset returns the physical byte offset of field i inside a PhysStruct
// under LLVM's layout rules (including explicit padding allocation sizes for
// packed fields).
func (t PhysType) FieldOffset(i int) int64 {
	r := t.rec()
	if r.kind != PhysStruct || i < 0 || i >= len(r.fields) {
		return 0
	}
	var off int64
	for k := 0; k < i; k++ {
		ft := t.cgu.Type(r.fields[k])
		if !r.packed {
			off = alignUpTypeOffset(off, ft.LLVMNaturalAlign())
		}
		off += ft.LLVMAllocSize()
	}
	if !r.packed {
		ft := t.cgu.Type(r.fields[i])
		off = alignUpTypeOffset(off, ft.LLVMNaturalAlign())
	}
	return off
}

// GoLayoutField is one field of a planned Go-ABI struct layout: either a real
// physical type (IsPadding false) or a synthetic padding run of PadBytes bytes.
// TypeID may legitimately be 0, so IsPadding is the authority.
type GoLayoutField struct {
	TypeID    TypeID
	PadBytes  int64
	IsPadding bool
}

// GoLayoutPlan describes how to express a struct whose Go ABI layout is given
// by Size, Align and Offsets using LIR/LLVM physical types whose own natural
// layout may differ (e.g. RV32/Xtensa i64:64 vs Go's 4-byte int64 alignment).
// Fields includes any synthetic padding runs; PhysIdx maps each input field
// index to its index in Fields.
type GoLayoutPlan struct {
	Size    int64
	Align   int64
	Packed  bool
	Fields  []GoLayoutField
	PhysIdx []int
}

// PlanGoLayoutStruct computes the physical representation of a Go-ABI struct
// under this CGU's LLVM layout rules. When forcePacked is true the explicit
// padding (packed) representation is always selected (HostLayout structs).
func (c *CGU) PlanGoLayoutStruct(size, align int64, offsets []int64, fields []TypeID, forcePacked bool) GoLayoutPlan {
	n := len(fields)
	plan := GoLayoutPlan{Size: size, Align: align, PhysIdx: make([]int, n)}
	if n == 0 || len(offsets) != n {
		return plan
	}
	naturalOK := !forcePacked
	maxFA := int64(1)
	natOff := int64(0)
	for i, fid := range fields {
		ft := c.Type(fid)
		fa := ft.LLVMNaturalAlign()
		if fa > maxFA {
			maxFA = fa
		}
		aligned := alignUpTypeOffset(natOff, fa)
		if aligned != offsets[i] {
			naturalOK = false
		}
		natOff = aligned + ft.LLVMAllocSize()
	}
	if naturalOK && align >= 1 && align >= maxFA && size%align == 0 {
		natSize := alignUpTypeOffset(natOff, maxFA)
		if natSize == size {
			plan.Fields = make([]GoLayoutField, n)
			for i, fid := range fields {
				plan.Fields[i] = GoLayoutField{TypeID: fid}
				plan.PhysIdx[i] = i
			}
			return plan
		}
		if natSize < size {
			plan.Fields = make([]GoLayoutField, n+1)
			for i, fid := range fields {
				plan.Fields[i] = GoLayoutField{TypeID: fid}
				plan.PhysIdx[i] = i
			}
			plan.Fields[n] = GoLayoutField{PadBytes: size - natOff, IsPadding: true}
			return plan
		}
	}
	plan.Packed = true
	out := make([]GoLayoutField, 0, n*2)
	var curOff int64
	for i, fid := range fields {
		if offsets[i] > curOff {
			out = append(out, GoLayoutField{PadBytes: offsets[i] - curOff, IsPadding: true})
			curOff = offsets[i]
		}
		plan.PhysIdx[i] = len(out)
		out = append(out, GoLayoutField{TypeID: fid})
		curOff = offsets[i] + c.Type(fid).Size()
	}
	if size > curOff {
		out = append(out, GoLayoutField{PadBytes: size - curOff, IsPadding: true})
	}
	plan.Fields = out
	return plan
}

// PlanGoResultTuple computes the physical layout of a Go multi-result return
// tuple whose logical result types are results, using their Go ABI alignment
// and size (the same rules Stage 6 applies with PlanResultLayout). The
// returned PhysIdx maps each logical result index to its field index in the
// physical struct, skipping synthetic padding fields.
func (c *CGU) PlanGoResultTuple(results []TypeID) GoLayoutPlan {
	n := len(results)
	offsets := make([]int64, n)
	var off, maxAlign int64 = 0, 1
	for i, rt := range results {
		pt := c.Type(rt)
		fa := max(pt.Align(), 1)
		if fa > maxAlign {
			maxAlign = fa
		}
		off = alignUpTypeOffset(off, fa)
		offsets[i] = off
		off += pt.Size()
	}
	return c.PlanGoLayoutStruct(alignUpTypeOffset(off, maxAlign), maxAlign, offsets, results, false)
}

func (t PhysType) String() string {
	if !t.Valid() {
		return "<invalid>"
	}
	return t.Kind().String()
}

// verifyTypes validates CGU.AddrSize and every physical type record in c.types,
// including fixed scalar storage widths, PhysPtr width consistency, non-zero
// scalar-element PhysVec lanes, array/vector element-size multiplication
// overflow, and struct minimum field-layout size/alignment bounds.
func (c *CGU) verifyTypes() error {
	if c == nil {
		return fmt.Errorf("lir: nil CGU")
	}
	if c.AddrSize != 2 && c.AddrSize != 4 && c.AddrSize != 8 {
		return fmt.Errorf("lir: invalid CGU AddrSize %d (expected 2, 4, or 8)", c.AddrSize)
	}
	if c.LLVMI64Align < 0 || (c.LLVMI64Align > 1 && c.LLVMI64Align&(c.LLVMI64Align-1) != 0) {
		return fmt.Errorf("lir: invalid CGU LLVMI64Align %d (expected 0 or a power of two)", c.LLVMI64Align)
	}
	for i := range c.types {
		r := &c.types[i]
		if r.id != TypeID(i) {
			return fmt.Errorf("lir: type[%d] has mismatched id %d", i, r.id)
		}
		if r.kind != PhysVoid && (r.align < 1 || r.align&(r.align-1) != 0) {
			return fmt.Errorf("lir: type[%d] (%s) has invalid align %d", i, r.kind, r.align)
		}
		if r.kind != PhysStruct && len(r.padFields) != 0 {
			return fmt.Errorf("lir: non-struct type[%d] (%s) has padFields", i, r.kind)
		}
		switch r.kind {
		case PhysVoid:
			if r.size != 0 {
				return fmt.Errorf("lir: type[%d] (void) has non-zero size %d", i, r.size)
			}
		case PhysI1, PhysI8, PhysI16, PhysI32, PhysI64, PhysF32, PhysF64:
			wantSize, _ := fixedScalarWidth(r.kind)
			if r.size != wantSize {
				return fmt.Errorf("lir: type[%d] (%s) declared size %d != fixed scalar width %d", i, r.kind, r.size, wantSize)
			}
		case PhysPtr:
			validAlign := r.align == c.AddrSize || (c.AddrSize == 2 && r.align == 1)
			if r.size != c.AddrSize || !validAlign {
				return fmt.Errorf("lir: type[%d] PhysPtr (size=%d, align=%d) disagrees with CGU AddrSize %d",
					i, r.size, r.align, c.AddrSize)
			}
		case PhysVec, PhysArray:
			if !c.ValidTypeID(r.elemID) || r.elemID >= r.id || c.types[r.elemID].kind == PhysVoid {
				return fmt.Errorf("lir: type[%d] (%s) has invalid elem TypeID %d", i, r.kind, r.elemID)
			}
			elem := &c.types[r.elemID]
			if r.kind == PhysVec {
				if r.arrayLen <= 0 {
					return fmt.Errorf("lir: type[%d] (vec) requires positive lane count, got %d", i, r.arrayLen)
				}
				if elem.kind < PhysI1 || elem.kind > PhysPtr {
					return fmt.Errorf("lir: type[%d] (vec) requires scalar elem kind, got %s", i, elem.kind)
				}
			} else if r.arrayLen < 0 {
				return fmt.Errorf("lir: type[%d] (%s) has negative len %d", i, r.kind, r.arrayLen)
			}
			var wantSize int64
			if r.arrayLen > 0 && elem.size > 0 {
				if r.arrayLen > math.MaxInt64/elem.size {
					return fmt.Errorf("lir: type[%d] (%s) size overflow (%d * %d)", i, r.kind, r.arrayLen, elem.size)
				}
				wantSize = r.arrayLen * elem.size
			}
			if r.size != wantSize {
				return fmt.Errorf("lir: type[%d] (%s) declared size %d != %d", i, r.kind, r.size, wantSize)
			}
			if r.align < elem.align {
				return fmt.Errorf("lir: type[%d] (%s) align %d < elem align %d", i, r.kind, r.align, elem.align)
			}
		case PhysStruct:
			if r.size < 0 {
				return fmt.Errorf("lir: type[%d] (struct) has negative size %d", i, r.size)
			}
			if len(r.padFields) != 0 && len(r.padFields) != len(r.fields) {
				return fmt.Errorf("lir: struct type[%d] padFields len %d != fields len %d", i, len(r.padFields), len(r.fields))
			}
			var offset int64
			var maxFieldAlign int64 = 1
			for fi, fid := range r.fields {
				if !c.ValidTypeID(fid) || fid >= r.id || c.types[fid].kind == PhysVoid {
					return fmt.Errorf("lir: struct type[%d] field %d has invalid TypeID %d", i, fi, fid)
				}
				ft := &c.types[fid]
				fa := int64(1)
				if !r.packed {
					fa = max(ft.align, 1)
					maxFieldAlign = max(maxFieldAlign, fa)
				}
				var ok bool
				offset, ok = alignUpChecked(offset, fa)
				if !ok || ft.size > math.MaxInt64-offset {
					return fmt.Errorf("lir: struct type[%d] field %d layout size overflow", i, fi)
				}
				offset += ft.size
			}
			if !r.packed && r.align < maxFieldAlign {
				return fmt.Errorf("lir: struct type[%d] align %d < max field align %d", i, r.align, maxFieldAlign)
			}
			minSize, ok := alignUpChecked(offset, r.align)
			if !ok {
				return fmt.Errorf("lir: struct type[%d] aligned size overflow", i)
			}
			if r.size < minSize {
				return fmt.Errorf("lir: struct type[%d] declared size %d < required layout size %d", i, r.size, minSize)
			}
			if r.size%r.align != 0 {
				return fmt.Errorf("lir: struct type[%d] declared size %d is not a multiple of align %d", i, r.size, r.align)
			}
		default:
			return fmt.Errorf("lir: type[%d] has unknown PhysKind %d", i, r.kind)
		}
	}
	return nil
}

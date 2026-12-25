package cabi

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/lir"
)

// TypeKind categorizes physical C ABI types reconstructed from lir.CGU.
type TypeKind uint8

const (
	KindVoid TypeKind = iota
	KindInt
	KindFloat
	KindPtr
	KindVector
	KindStruct
	KindArray
)

// Field describes one real (non-padding) field inside a C struct Type.
type Field struct {
	Offset int64
	Type   Type
}

// Type is a pure-data C ABI layout model built from backend-agnostic lir.CGU
// physical types, omitting artificial alignment padding fields recorded in
// lir.PhysType.IsPaddingField while preserving real user fields like [4]byte.
type Type struct {
	Kind     TypeKind
	Size     int64
	Align    int64
	PhysKind lir.PhysKind
	Sign     lir.IntSign
	Elem     *Type
	Length   int64
	Fields   []Field
}

// FromLIRType reconstructs a C ABI Type tree from cgu.Type(tid).
func FromLIRType(cgu *lir.CGU, tid lir.TypeID, sign lir.IntSign) Type {
	if cgu == nil || !cgu.ValidTypeID(tid) {
		return Type{Kind: KindVoid, Align: 1}
	}
	pt := cgu.Type(tid)
	al := max(pt.Align(), 1)
	switch pt.Kind() {
	case lir.PhysVoid:
		return Type{Kind: KindVoid, Size: 0, Align: 1, PhysKind: lir.PhysVoid}
	case lir.PhysI1, lir.PhysI8, lir.PhysI16, lir.PhysI32, lir.PhysI64:
		return Type{Kind: KindInt, Size: pt.Size(), Align: al, PhysKind: pt.Kind(), Sign: sign}
	case lir.PhysF32, lir.PhysF64:
		return Type{Kind: KindFloat, Size: pt.Size(), Align: al, PhysKind: pt.Kind()}
	case lir.PhysPtr:
		return Type{Kind: KindPtr, Size: pt.Size(), Align: al, PhysKind: lir.PhysPtr}
	case lir.PhysVec:
		elem := FromLIRType(cgu, pt.Elem().ID(), lir.SignUnknown)
		return Type{
			Kind:     KindVector,
			Size:     pt.Size(),
			Align:    al,
			PhysKind: lir.PhysVec,
			Elem:     &elem,
			Length:   pt.ArrayLen(),
		}
	case lir.PhysArray:
		elem := FromLIRType(cgu, pt.Elem().ID(), lir.SignUnknown)
		return Type{
			Kind:     KindArray,
			Size:     pt.Size(),
			Align:    al,
			PhysKind: lir.PhysArray,
			Elem:     &elem,
			Length:   pt.ArrayLen(),
		}
	case lir.PhysStruct:
		fields := make([]Field, 0, pt.NumFields())
		for i := range pt.NumFields() {
			// Skip artificial alignment padding materialized by typelayout;
			// real user fields (e.g. [4]byte) have IsPaddingField(i) == false
			// and are preserved for exact SysV/RISC-V/HFA classification.
			if pt.IsPaddingField(i) {
				continue
			}
			fields = append(fields, Field{
				Offset: pt.FieldOffset(i),
				Type:   FromLIRType(cgu, pt.FieldID(i), lir.SignUnknown),
			})
		}
		return Type{
			Kind:     KindStruct,
			Size:     pt.Size(),
			Align:    al,
			PhysKind: lir.PhysStruct,
			Fields:   fields,
		}
	default:
		return Type{Kind: KindVoid, Align: 1}
	}
}

func alignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

// PackResultTuple packs a multi-return lir.FuncSig into a synthetic C struct
// Type and per-result byte offsets matching Go/_cgo_export.h struct returns.
func PackResultTuple(cgu *lir.CGU, sig lir.FuncSig) (Type, []int64) {
	offs := make([]int64, len(sig.Results))
	fields := make([]Field, len(sig.Results))
	var off int64
	var maxAlign int64 = 1
	for i := range sig.Results {
		rs := sig.ResultSpecAt(i)
		ct := FromLIRType(cgu, rs.EffectiveType(), rs.Sign)
		al := max(ct.Align, 1)
		maxAlign = max(maxAlign, al)
		off = alignUp(off, al)
		offs[i] = off
		fields[i] = Field{Offset: off, Type: ct}
		off += ct.Size
	}
	size := alignUp(off, maxAlign)
	return Type{
		Kind:     KindStruct,
		Size:     size,
		Align:    maxAlign,
		PhysKind: lir.PhysStruct,
		Fields:   fields,
	}, offs
}

// CoerceKind identifies the LLVM scalar/vector/array type of a coerced ABI piece
// without mutating the frozen lir.CGU type table.
type CoerceKind uint8

const (
	CoerceNone CoerceKind = iota
	CoerceI8
	CoerceI16
	CoerceI32
	CoerceI64
	CoerceF32
	CoerceF64
	CoercePtr
	CoerceVec2F32
	CoerceArray
)

// CoerceType describes one LLVM physical coerced register chunk.
type CoerceType struct {
	Kind  CoerceKind
	Elem  CoerceKind // Element kind when Kind == CoerceArray
	Count int64      // Element count when Kind == CoerceArray
}

// CoerceInt returns the smallest power-of-two integer CoerceType holding sz bytes.
func CoerceInt(sz int64) CoerceType {
	switch {
	case sz <= 1:
		return CoerceType{Kind: CoerceI8}
	case sz <= 2:
		return CoerceType{Kind: CoerceI16}
	case sz <= 4:
		return CoerceType{Kind: CoerceI32}
	default:
		return CoerceType{Kind: CoerceI64}
	}
}

// CoerceArrayOf returns an LLVM array CoerceType `[count x elem]`, or the
// scalar element directly when count <= 1.
func CoerceArrayOf(elem CoerceKind, count int64) CoerceType {
	if count <= 1 {
		return CoerceType{Kind: elem}
	}
	return CoerceType{Kind: CoerceArray, Elem: elem, Count: count}
}

func coerceKindLLVM(k CoerceKind) string {
	switch k {
	case CoerceI8:
		return "i8"
	case CoerceI16:
		return "i16"
	case CoerceI32:
		return "i32"
	case CoerceI64:
		return "i64"
	case CoerceF32:
		return "float"
	case CoerceF64:
		return "double"
	case CoercePtr:
		return "ptr"
	case CoerceVec2F32:
		return "<2 x float>"
	default:
		return "void"
	}
}

// LLVMString formats c as valid LLVM IR type syntax.
func (c CoerceType) LLVMString() string {
	if c.Kind == CoerceArray {
		return fmt.Sprintf("[%d x %s]", c.Count, coerceKindLLVM(c.Elem))
	}
	return coerceKindLLVM(c.Kind)
}

func coerceKindSize(k CoerceKind, addrSize int64) int64 {
	switch k {
	case CoerceI8:
		return 1
	case CoerceI16:
		return 2
	case CoerceI32, CoerceF32:
		return 4
	case CoerceI64, CoerceF64, CoerceVec2F32:
		return 8
	case CoercePtr:
		return addrSize
	default:
		return 0
	}
}

// Size returns the byte size of c for a target with pointer width addrSize.
func (c CoerceType) Size(addrSize int64) int64 {
	if c.Kind == CoerceArray {
		return c.Count * coerceKindSize(c.Elem, addrSize)
	}
	return coerceKindSize(c.Kind, addrSize)
}

func coerceKindAlign(k CoerceKind, addrSize, i64Align int64) int64 {
	switch k {
	case CoerceI8:
		return 1
	case CoerceI16:
		return 2
	case CoerceI32, CoerceF32:
		return 4
	case CoerceI64, CoerceF64:
		return max(i64Align, 1)
	case CoerceVec2F32:
		return 8
	case CoercePtr:
		return max(addrSize, 1)
	default:
		return 1
	}
}

// Align returns the ABI alignment of c on target t.
func (c CoerceType) Align(t Target) int64 {
	if c.Kind == CoerceArray {
		return coerceKindAlign(c.Elem, t.AddrSize, t.I64Align)
	}
	return coerceKindAlign(c.Kind, t.AddrSize, t.I64Align)
}

// CoerceBufferLayout returns the safe stack-slot (size, align) large enough to
// hold both dataSize bytes and all coerced chunk loads/stores.
func CoerceBufferLayout(t Target, dataSize, dataAlign int64, types []CoerceType, offsets []int64) (size, align int64) {
	size = dataSize
	align = max(dataAlign, 1)
	for i, ct := range types {
		if end := offsets[i] + ct.Size(t.AddrSize); end > size {
			size = end
		}
		if ca := ct.Align(t); ca > align {
			align = ca
		}
	}
	if size < 1 {
		size = 1
	}
	return size, align
}

// OffsetSafeAlign returns the largest power-of-two alignment <= min(baseAlign, wantAlign)
// that evenly divides offset.
func OffsetSafeAlign(baseAlign, offset, wantAlign int64) int64 {
	al := min(max(baseAlign, 1), max(wantAlign, 1))
	for al > 1 && offset%al != 0 {
		al >>= 1
	}
	return max(al, 1)
}

// ClassifyHFA reports whether ty is a Homogeneous Floating-Point Aggregate of
// 1..maxElems contiguous identical float32 or float64 leaves (ignoring zero-sized
// marker fields such as structs.HostLayout).
func ClassifyHFA(ty Type, maxElems int) (CoerceKind, int, bool) {
	if ty.Size <= 0 {
		return CoerceNone, 0, false
	}
	var baseSize int64
	count := 0
	var expectedOff int64
	var walk func(cur Type, baseOff int64) bool
	walk = func(cur Type, baseOff int64) bool {
		if cur.Size == 0 {
			return true
		}
		switch cur.Kind {
		case KindFloat:
			if baseOff != expectedOff {
				return false
			}
			if baseSize == 0 {
				baseSize = cur.Size
			} else if baseSize != cur.Size {
				return false
			}
			count++
			expectedOff += cur.Size
			return count <= maxElems
		case KindArray:
			if cur.Elem == nil || cur.Length <= 0 {
				return true
			}
			for i := int64(0); i < cur.Length; i++ {
				if !walk(*cur.Elem, baseOff+i*cur.Elem.Size) {
					return false
				}
			}
			return true
		case KindStruct:
			for _, f := range cur.Fields {
				if f.Type.Size == 0 {
					continue
				}
				if !walk(f.Type, baseOff+f.Offset) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	if !walk(ty, 0) || baseSize == 0 || count == 0 || count > maxElems || expectedOff != ty.Size {
		return CoerceNone, 0, false
	}
	if baseSize == 4 {
		return CoerceF32, count, true
	}
	return CoerceF64, count, true
}

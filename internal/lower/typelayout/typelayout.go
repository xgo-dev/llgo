// Package typelayout provides the canonical Stage 6 GoIR-to-LIR physical type
// mapper and large-aggregate SRet/ByVal call-signature layout shared by
// internal/lower, internal/lower/staticdata, and internal/lower/reflectdata.
package typelayout

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// MaxScalarAggregateBytes is the Stage 6 scalar-SROA ceiling above which
// aggregate values (PhysArray / PhysStruct) must be lowered by address
// (OpGEP/OpFieldPtr + OpMemcpy/OpMemmove/OpMemset + sret/byval).
const MaxScalarAggregateBytes int64 = 64

// AlignUp rounds v up to the next multiple of power-of-two align.
func AlignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

// LowerCallConv converts a directive calling convention to its physical LIR
// kind via the canonical lir.CallConvSpec table.
func LowerCallConv(cc directive.CallConv) lir.CallConv {
	if lcc, ok := lir.ParseCallConv(cc.String()); ok {
		return lcc
	}
	return lir.CCGo
}

// IsLargeAggregate reports whether t is an array or struct larger than
// MaxScalarAggregateBytes and therefore lowered strictly by address.
func IsLargeAggregate(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeArray, goir.TypeStruct:
		return t.Size() > MaxScalarAggregateBytes
	}
	return false
}

type arrayKey struct {
	elem lir.TypeID
	n    int64
}

// Mapper deterministically lowers GoIR types to physical LIR types inside cgu
// while deduplicating array and struct records so staticdata, reflectdata, and
// lower share identical lir.TypeIDs.
type Mapper struct {
	Pkg        *goir.Package
	CGU        *lir.CGU
	WordSize   int64
	AddrSize   int64
	I64Align   int64
	WordAlign  int64
	GoPtrAlign int64
	PtrAlign   int64

	// llvmWideAlign is the LLVM DataLayout alignment of i64/f64 when it is
	// wider than the Go alignment (RV32 uses i64:64). Zero keeps the
	// legacy PhysType.LLVMNaturalAlign() rule.
	llvmWideAlign int64

	VoidT          lir.TypeID
	I1T            lir.TypeID
	I8T            lir.TypeID
	I16T           lir.TypeID
	I32T           lir.TypeID
	I64T           lir.TypeID
	F32T           lir.TypeID
	F64T           lir.TypeID
	PtrT           lir.TypeID
	WordT          lir.TypeID
	GoPtrMemT      lir.TypeID
	StrHdrT        lir.TypeID
	SliceHdrT      lir.TypeID
	IfaceHdrT      lir.TypeID
	Complex64T     lir.TypeID
	Complex128T    lir.TypeID
	MapAccess2RetT lir.TypeID

	IfaceDataFieldIdx int
	StrLenFieldIdx    int
	SliceLenFieldIdx  int
	SliceCapFieldIdx  int

	memCache           map[goir.TypeID]lir.TypeID
	ssaCache           map[goir.TypeID]lir.TypeID
	arrayCache         map[arrayKey]lir.TypeID
	vecCache           map[arrayKey]lir.TypeID
	structCache        map[string]lir.TypeID
	structPhysFieldIdx map[goir.TypeID][]int
}

// NewMapper creates a Mapper bound to (pkg, cgu, spec) and pre-interns the
// canonical primitive and runtime-header physical types once.
func NewMapper(pkg *goir.Package, cgu *lir.CGU, spec *target.Spec) *Mapper {
	ws := pkg.WordSize()
	as := cgu.AddrSize
	i64Align := ws
	if spec != nil && spec.Info().I64Align > 0 {
		i64Align = spec.Info().I64Align
	} else if as == 2 {
		i64Align = 1
	}
	if spec != nil && cgu.LLVMI64Align == 0 && spec.Info().LLVMI64Align > 0 {
		cgu.LLVMI64Align = spec.Info().LLVMI64Align
	}
	wordAlign := min(ws, i64Align)
	ptrAlign := min(as, i64Align)

	llvmWideAlign := int64(0)
	if spec != nil && (spec.Caps().Has(target.CapRISCV32) || spec.Caps().Has(target.CapXtensa)) && i64Align < 8 {
		// The RV32 and Xtensa LLVM DataLayouts use i64:64 (and f64:64) even
		// though Go aligns 64-bit values to 4 on those targets. Keeping both
		// values lets the mapper choose an explicit-padding LIR layout without
		// changing either ABI. wasm32 already has Go I64Align 8, and arm/thumb
		// targets are intentionally left on the legacy path for now.
		llvmWideAlign = 8
	}
	if llvmWideAlign > 0 {
		cgu.SetLLVMWideAlign(llvmWideAlign)
	} else if existing := cgu.LLVMWideAlign(); existing > 0 {
		llvmWideAlign = existing
	}
	m := &Mapper{
		Pkg:                pkg,
		CGU:                cgu,
		WordSize:           ws,
		AddrSize:           as,
		I64Align:           i64Align,
		WordAlign:          wordAlign,
		GoPtrAlign:         ws,
		PtrAlign:           ptrAlign,
		llvmWideAlign:      llvmWideAlign,
		memCache:           make(map[goir.TypeID]lir.TypeID, pkg.NumTypes()),
		ssaCache:           make(map[goir.TypeID]lir.TypeID, pkg.NumTypes()),
		arrayCache:         make(map[arrayKey]lir.TypeID),
		vecCache:           make(map[arrayKey]lir.TypeID),
		structCache:        make(map[string]lir.TypeID),
		structPhysFieldIdx: make(map[goir.TypeID][]int),
	}

	m.VoidT = cgu.AddType(lir.PhysVoid, 0, 1)
	m.I1T = cgu.AddType(lir.PhysI1, 1, 1)
	m.I8T = cgu.AddType(lir.PhysI8, 1, 1)
	m.I16T = cgu.AddType(lir.PhysI16, 2, min(2, i64Align))
	m.I32T = cgu.AddType(lir.PhysI32, 4, min(4, i64Align))
	m.I64T = cgu.AddType(lir.PhysI64, 8, i64Align)
	m.F32T = cgu.AddType(lir.PhysF32, 4, min(4, i64Align))
	m.F64T = cgu.AddType(lir.PhysF64, 8, i64Align)
	m.PtrT = cgu.AddType(lir.PhysPtr, as, ptrAlign)
	if ws == 8 {
		m.WordT = m.I64T
	} else {
		m.WordT = m.I32T
	}
	switch {
	case ws == 8 && as == 4:
		// Official Go Wasm32 model: 8-byte Go pointer slot storing 4-byte address + 4B pad.
		m.GoPtrMemT = cgu.AddStructType(8, 8, false, m.PtrT, m.I32T)
		m.IfaceHdrT = cgu.AddStructType(16, 8, false, m.PtrT, m.I32T, m.PtrT, m.I32T)
		m.IfaceDataFieldIdx = 2
		m.StrHdrT = cgu.AddStructType(2*ws, wordAlign, false, m.PtrT, m.WordT)
		m.SliceHdrT = cgu.AddStructType(3*ws, wordAlign, false, m.PtrT, m.WordT, m.WordT)
		m.StrLenFieldIdx = 1
		m.SliceLenFieldIdx = 1
		m.SliceCapFieldIdx = 2
	case ws == 4 && as == 2:
		// 16-bit AVR with Go-spec 32-bit int/uint/word (ws=4, as=2, i64Align=1):
		// Go pointer-bearing slots occupy 4 bytes ({ptr, i16}) and align to ws=4
		// so every pointer field lands on an exact word boundary for GC bitmaps
		// while preserving 16-bit physical addresses and 1-byte scalar alignment.
		m.GoPtrMemT = cgu.AddStructType(4, ws, false, m.PtrT, m.I16T)
		m.IfaceHdrT = cgu.AddStructType(8, ws, false, m.PtrT, m.I16T, m.PtrT, m.I16T)
		m.IfaceDataFieldIdx = 2
		m.StrHdrT = cgu.AddStructType(8, ws, false, m.PtrT, m.I16T, m.WordT)
		m.SliceHdrT = cgu.AddStructType(12, ws, false, m.PtrT, m.I16T, m.WordT, m.WordT)
		m.StrLenFieldIdx = 2
		m.SliceLenFieldIdx = 2
		m.SliceCapFieldIdx = 3
	default:
		m.GoPtrMemT = m.PtrT
		m.IfaceHdrT = cgu.AddStructType(2*ws, wordAlign, false, m.PtrT, m.PtrT)
		m.IfaceDataFieldIdx = 1
		m.StrHdrT = cgu.AddStructType(2*ws, wordAlign, false, m.PtrT, m.WordT)
		m.SliceHdrT = cgu.AddStructType(3*ws, wordAlign, false, m.PtrT, m.WordT, m.WordT)
		m.StrLenFieldIdx = 1
		m.SliceLenFieldIdx = 1
		m.SliceCapFieldIdx = 2
	}
	m.Complex64T = cgu.AddStructType(8, min(4, i64Align), false, m.F32T, m.F32T)
	// On RV32/Xtensa LLVM aligns { f64, f64 } to 8 while Go/LLVM-packed
	// layout keeps it 16 bytes with fields at 0 and 8. Register it as packed
	// so both layouts agree (the same shape lowerStructMemType produces for
	// a Go struct of two float64 fields on those targets).
	m.Complex128T = cgu.AddStructType(16, i64Align, llvmWideAlign > 0, m.F64T, m.F64T)
	m.MapAccess2RetT = cgu.AddStructType(AlignUp(as+1, ptrAlign), ptrAlign, false, m.PtrT, m.I1T)
	return m
}

// InternArrayType returns a deduplicated [n]elem physical LIR type.
func (m *Mapper) InternArrayType(elem lir.TypeID, n int64) lir.TypeID {
	key := arrayKey{elem: elem, n: n}
	if id, ok := m.arrayCache[key]; ok {
		return id
	}
	id := m.CGU.AddArrayType(elem, n)
	m.arrayCache[key] = id
	return id
}

// InternVecType returns a deduplicated <n x elem> physical LIR vector type.
func (m *Mapper) InternVecType(elem lir.TypeID, n int64) lir.TypeID {
	key := arrayKey{elem: elem, n: n}
	if id, ok := m.vecCache[key]; ok {
		return id
	}
	for i := range m.CGU.NumTypes() {
		t := m.CGU.Type(lir.TypeID(i))
		if t.Kind() == lir.PhysVec && t.Elem().ID() == elem && t.ArrayLen() == n {
			m.vecCache[key] = t.ID()
			return t.ID()
		}
	}
	id := m.CGU.AddVecType(elem, n)
	m.vecCache[key] = id
	return id
}

// llvmNaturalAlign returns the alignment LLVM assigns to '*pt* under this
// mapper's target DataLayout; PhysType implements the CGU-wide rule.
func (m *Mapper) llvmNaturalAlign(pt lir.PhysType) int64 {
	return pt.LLVMNaturalAlign()
}

// llvmAllocSize returns the allocation size LLVM assigns to pt, including
// padding from its own ABI layout (e.g. an unpacked RV32 { i64, i64 } is 16
// bytes and 8-aligned).
func (m *Mapper) llvmAllocSize(pt lir.PhysType) int64 {
	return pt.LLVMAllocSize()
}

// InternStructType returns a deduplicated physical LIR struct type.
func (m *Mapper) InternStructType(size, align int64, packed bool, fields ...lir.TypeID) lir.TypeID {
	return m.InternStructTypeWithPadding(size, align, packed, fields, nil)
}

// InternStructTypeWithPadding returns a deduplicated physical LIR struct type,
// preserving artificial padding flags so materialized `[N x i8]` padding is
// never merged with real user `[N]byte` fields.
func (m *Mapper) InternStructTypeWithPadding(size, align int64, packed bool, fields []lir.TypeID, padFields []bool) lir.TypeID {
	hasPad := false
	for _, isPad := range padFields {
		if isPad {
			hasPad = true
			break
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d:%d:%v:", size, align, packed)
	for i, fid := range fields {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", fid)
		if hasPad && i < len(padFields) && padFields[i] {
			sb.WriteByte('P')
		}
	}
	key := sb.String()
	if id, ok := m.structCache[key]; ok {
		return id
	}
	var id lir.TypeID
	if hasPad {
		id = m.CGU.AddStructTypeWithPadding(size, align, packed, fields, padFields)
	} else {
		id = m.CGU.AddStructType(size, align, packed, fields...)
	}
	m.structCache[key] = id
	return id
}

// IntSignForGoIR maps a GoIR basic integer/bool kind to its backend-agnostic
// lir.IntSign semantic marker.
func IntSignForGoIR(k goir.TypeKind) lir.IntSign {
	switch k {
	case goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64, goir.TypeInt:
		return lir.SignSigned
	case goir.TypeBool, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		return lir.SignUnsigned
	default:
		return lir.SignUnknown
	}
}

// StructPhysFieldIndices returns the Go field index -> physical LIR struct field
// index map populated by LowerMemType for struct type tid.
func (m *Mapper) StructPhysFieldIndices(tid goir.TypeID) []int {
	return m.structPhysFieldIdx[tid]
}

// DirectIfaceLeafPath returns the physical OpSelectN / OpInsertValue index path
// from an SSA value of direct-iface type t to its sole PhysPtr leaf.
// Primitive single-pointer kinds return (nil, true) because their SSA type is
// already bare PhysPtr.
func (m *Mapper) DirectIfaceLeafPath(t goir.Type) ([]int, bool) {
	if !goir.IsDirectIface(t) {
		return nil, false
	}
	if goir.IsSingleGoPtrKind(t) {
		return nil, true
	}
	switch t.Kind() {
	case goir.TypeArray:
		elem := t.Elem()
		if goir.IsSingleGoPtrKind(elem) {
			if m.GoPtrMemT != m.PtrT {
				return []int{0, 0}, true
			}
			return []int{0}, true
		}
		sub, ok := m.DirectIfaceLeafPath(elem)
		if !ok {
			return nil, false
		}
		path := make([]int, 1+len(sub))
		path[0] = 0
		copy(path[1:], sub)
		return path, true
	case goir.TypeStruct:
		if t.NumFields() != 1 {
			return nil, false
		}
		if _, err := m.LowerMemType(t.ID()); err != nil {
			return nil, false
		}
		physIdx := m.StructPhysFieldIndices(t.ID())
		ft := t.FieldType(0)
		fPhys := 0
		if len(physIdx) > 0 {
			fPhys = physIdx[0]
		}
		if goir.IsSingleGoPtrKind(ft) {
			if m.GoPtrMemT != m.PtrT {
				return []int{fPhys, 0}, true
			}
			return []int{fPhys}, true
		}
		sub, ok := m.DirectIfaceLeafPath(ft)
		if !ok {
			return nil, false
		}
		path := make([]int, 1+len(sub))
		path[0] = fPhys
		copy(path[1:], sub)
		return path, true
	default:
		return nil, false
	}
}

// LowerMemType lowers a GoIR type to its physical in-memory layout type.
func (m *Mapper) LowerMemType(tid goir.TypeID) (lir.TypeID, error) {
	if uint64(tid) >= uint64(m.Pkg.NumTypes()) {
		return 0, fmt.Errorf("typelayout: invalid goir.TypeID %d", tid)
	}
	if phys, ok := m.memCache[tid]; ok {
		return phys, nil
	}
	t := m.Pkg.Type(tid)
	if !t.IsComplete() {
		return 0, fmt.Errorf("typelayout: incomplete goir type %q (TypeID %d)", t.Name(), tid)
	}

	var phys lir.TypeID
	var err error
	switch t.Kind() {
	case goir.TypeVoid:
		phys = m.VoidT
	case goir.TypeBool:
		phys = m.I1T
	case goir.TypeInt8, goir.TypeUint8:
		phys = m.I8T
	case goir.TypeInt16, goir.TypeUint16:
		phys = m.I16T
	case goir.TypeInt32, goir.TypeUint32:
		phys = m.I32T
	case goir.TypeInt64, goir.TypeUint64:
		phys = m.I64T
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		phys = m.WordT
	case goir.TypeFloat32:
		phys = m.F32T
	case goir.TypeFloat64:
		phys = m.F64T
	case goir.TypeComplex64:
		phys = m.Complex64T
	case goir.TypeComplex128:
		phys = m.Complex128T
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan:
		phys = m.GoPtrMemT
	case goir.TypeFunc:
		if t.IsNativeFunc() {
			phys = m.PtrT
		} else {
			// Go funcval is a single word (*runtime.funcval) in Go ABI.
			phys = m.GoPtrMemT
		}
	case goir.TypeString:
		phys = m.StrHdrT
	case goir.TypeSlice:
		phys = m.SliceHdrT
	case goir.TypeInterface:
		phys = m.IfaceHdrT
	case goir.TypeArray:
		var elem lir.TypeID
		if elem, err = m.LowerMemType(t.Elem().ID()); err == nil {
			phys = m.InternArrayType(elem, t.ArrayLen())
		}
	case goir.TypeVector:
		var elem lir.TypeID
		if elem, err = m.LowerSSAType(t.Elem().ID()); err == nil {
			phys = m.InternVecType(elem, t.ArrayLen())
		}
	case goir.TypeStruct:
		phys, err = m.lowerStructMemType(t)
	default:
		err = fmt.Errorf("typelayout: unsupported goir type kind %s (TypeID %d)", t.Kind(), tid)
	}
	if err != nil {
		return 0, err
	}
	m.memCache[tid] = phys
	return phys, nil
}

// LowerSSAType lowers a GoIR type to its physical SSA value type.
// Large aggregates (> MaxScalarAggregateBytes) ALWAYS lower to PhysPtr.
func (m *Mapper) LowerSSAType(tid goir.TypeID) (lir.TypeID, error) {
	if uint64(tid) >= uint64(m.Pkg.NumTypes()) {
		return 0, fmt.Errorf("typelayout: invalid goir.TypeID %d", tid)
	}
	if phys, ok := m.ssaCache[tid]; ok {
		return phys, nil
	}
	t := m.Pkg.Type(tid)
	if !t.IsComplete() {
		return 0, fmt.Errorf("typelayout: incomplete goir type %q (TypeID %d)", t.Name(), tid)
	}

	var phys lir.TypeID
	var err error
	switch t.Kind() {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan, goir.TypeFunc:
		phys = m.PtrT
	default:
		if IsLargeAggregate(t) {
			phys = m.PtrT
		} else {
			phys, err = m.LowerMemType(tid)
		}
	}
	if err != nil {
		return 0, err
	}
	m.ssaCache[tid] = phys
	return phys, nil
}

// InternGoLayoutStruct interns a physical struct whose Go ABI layout is given
// by size, align and the byte offset of each field. It chooses an unpacked
// struct when LLVM's natural layout under this target agrees, and an
// explicit-padding packed struct otherwise. forcePacked selects the packed
// representation (used for HostLayout structs). The returned slice maps each
// input field index to its index in the physical struct.
func (m *Mapper) internGoLayoutPlan(plan lir.GoLayoutPlan) lir.TypeID {
	out := make([]lir.TypeID, len(plan.Fields))
	padFlags := make([]bool, len(plan.Fields))
	for i, f := range plan.Fields {
		if f.IsPadding {
			out[i] = m.InternArrayType(m.I8T, f.PadBytes)
			padFlags[i] = true
		} else {
			out[i] = f.TypeID
		}
	}
	return m.InternStructTypeWithPadding(plan.Size, plan.Align, plan.Packed, out, padFlags)
}

// InternGoLayoutPlan interns the physical struct described by plan.
func (m *Mapper) InternGoLayoutPlan(plan lir.GoLayoutPlan) lir.TypeID {
	return m.internGoLayoutPlan(plan)
}

func (m *Mapper) InternGoLayoutStruct(fields []lir.TypeID, offsets []int64, size, align int64, forcePacked bool) (lir.TypeID, []int) {
	plan := m.CGU.PlanGoLayoutStruct(size, align, offsets, fields, forcePacked)
	return m.internGoLayoutPlan(plan), plan.PhysIdx
}

func (m *Mapper) lowerStructMemType(t goir.Type) (lir.TypeID, error) {
	align := max(t.Align(), 1)
	if t.NumFields() == 0 {
		if t.Size() > 0 {
			pad := []lir.TypeID{m.InternArrayType(m.I8T, t.Size())}
			return m.InternStructTypeWithPadding(t.Size(), align, false, pad, []bool{true}), nil
		}
		return m.InternStructType(t.Size(), align, false), nil
	}
	fields := make([]lir.TypeID, t.NumFields())
	offsets := make([]int64, t.NumFields())
	for i := range t.NumFields() {
		f := t.Field(i)
		var ftID lir.TypeID
		var err error
		if t.HasHostLayout() && m.AddrSize == 2 {
			ftGo := m.Pkg.Type(f.TypeID)
			if ftGo.Kind() == goir.TypePointer || ftGo.Kind() == goir.TypeUnsafePtr {
				ftID = m.PtrT
			}
		}
		if ftID == 0 {
			ftID, err = m.LowerMemType(f.TypeID)
			if err != nil {
				return 0, err
			}
		}
		fields[i] = ftID
		offsets[i] = f.Offset
	}
	tid, physIdx := m.InternGoLayoutStruct(fields, offsets, t.Size(), align, t.HasHostLayout())
	m.structPhysFieldIdx[t.ID()] = physIdx
	return tid, nil
}

// ResultLayout describes how a function's Go return tuple lowers to either
// direct physical results (single scalar/aggregate or <= 64B multi-return
// struct) or a single LLVM-compliant ParamSRet buffer at physical index 0.
type ResultLayout struct {
	HasSRet          bool
	SRetSpec         lir.ParamSpec
	SRetSize         int64
	SRetAlign        int64
	SRetResultOffset []int64
	Results          []lir.TypeID
	ResultSpecs      []lir.ResultSpec
	MultiRetStruct   lir.TypeID
	// MultiRetPhysIdx maps each logical result index to its field index in
	// MultiRetStruct, skipping explicit padding fields inserted when Go's
	// offsets differ from LLVM's natural layout (RV32/Xtensa).
	MultiRetPhysIdx []int
}

// ResultFieldIndex returns the physical tuple field index for logical result i.
func (rl ResultLayout) ResultFieldIndex(i int) int {
	if i >= 0 && i < len(rl.MultiRetPhysIdx) {
		return rl.MultiRetPhysIdx[i]
	}
	return i
}

// PlanResultLayout computes the canonical Stage 6 return ABI layout shared by
// internal/lower and internal/lower/reflectdata value-receiver thunks.
func (m *Mapper) PlanResultLayout(resTypes []goir.Type) (ResultLayout, error) {
	var rl ResultLayout
	if len(resTypes) == 0 {
		return rl, nil
	}
	useSRet := false
	physRes := make([]lir.TypeID, len(resTypes))
	resSpecs := make([]lir.ResultSpec, len(resTypes))
	var retTupleOff int64
	var retTupleMaxAlign int64 = 1
	for i, rt := range resTypes {
		if IsLargeAggregate(rt) {
			useSRet = true
			break
		}
		physT, err := m.LowerSSAType(rt.ID())
		if err != nil {
			return ResultLayout{}, err
		}
		physRes[i] = physT
		resSpecs[i] = lir.ResultSpec{
			TypeID: physT,
			Sign:   IntSignForGoIR(rt.Kind()),
		}
		pt := m.CGU.Type(physT)
		fa := max(pt.Align(), 1)
		retTupleMaxAlign = max(retTupleMaxAlign, fa)
		retTupleOff = AlignUp(retTupleOff, fa) + pt.Size()
	}
	if !useSRet && len(resTypes) >= 2 && AlignUp(retTupleOff, retTupleMaxAlign) > MaxScalarAggregateBytes {
		useSRet = true
	}

	if useSRet {
		rl.HasSRet = true
		rl.SRetResultOffset = make([]int64, len(resTypes))
		var off int64
		var maxAlign int64 = 1
		for i, rt := range resTypes {
			fa := max(rt.Align(), 1)
			maxAlign = max(maxAlign, fa)
			off = AlignUp(off, fa)
			rl.SRetResultOffset[i] = off
			off += rt.Size()
		}
		rl.SRetAlign = maxAlign
		rl.SRetSize = max(AlignUp(off, maxAlign), 1)
		var logicalT lir.TypeID
		if len(resTypes) == 1 {
			memT, err := m.LowerMemType(resTypes[0].ID())
			if err != nil {
				return ResultLayout{}, err
			}
			logicalT = memT
		}
		rl.SRetSpec = lir.ParamSpec{
			TypeID:      m.PtrT,
			LogicalType: logicalT,
			Attr:        lir.ParamSRet,
			ByValSize:   rl.SRetSize,
		}
		return rl, nil
	}

	rl.Results = physRes
	rl.ResultSpecs = resSpecs
	if len(physRes) >= 2 {
		plan := m.CGU.PlanGoResultTuple(physRes)
		rl.MultiRetStruct = m.internGoLayoutPlan(plan)
		rl.MultiRetPhysIdx = plan.PhysIdx
	}
	return rl, nil
}

// ParamSpecFor lowers one Go parameter type to its physical ParamSpec (using
// ParamByVal with LogicalType for > MaxScalarAggregateBytes aggregates).
func (m *Mapper) ParamSpecFor(pt goir.Type) (lir.ParamSpec, bool, error) {
	if IsLargeAggregate(pt) {
		memT, err := m.LowerMemType(pt.ID())
		if err != nil {
			return lir.ParamSpec{}, false, err
		}
		return lir.ParamSpec{
			TypeID:      m.PtrT,
			LogicalType: memT,
			Attr:        lir.ParamByVal,
			ByValSize:   pt.Size(),
		}, true, nil
	}
	physT, err := m.LowerSSAType(pt.ID())
	if err != nil {
		return lir.ParamSpec{}, false, err
	}
	return lir.ParamSpec{
		TypeID: physT,
		Sign:   IntSignForGoIR(pt.Kind()),
	}, false, nil
}

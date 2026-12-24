package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// typeLowerer deterministically maps GoIR types into physical LIR types
// preserving exact Go ABI sizes, alignments, and Wasm32/ILP32/LP64 pointer models.
type typeLowerer struct {
	pkg      *goir.Package
	cgu      *lir.CGU
	wordSize int64
	addrSize int64
	i64Align int64

	voidT          lir.TypeID
	i1T            lir.TypeID
	i8T            lir.TypeID
	i16T           lir.TypeID
	i32T           lir.TypeID
	i64T           lir.TypeID
	f32T           lir.TypeID
	f64T           lir.TypeID
	ptrT           lir.TypeID
	wordT          lir.TypeID
	goPtrMemT      lir.TypeID
	strHdrT        lir.TypeID
	sliceHdrT      lir.TypeID
	ifaceHdrT      lir.TypeID
	complex64T     lir.TypeID
	complex128T    lir.TypeID
	mapAccess2RetT lir.TypeID

	ifaceDataFieldIdx int

	memCache           map[goir.TypeID]lir.TypeID
	ssaCache           map[goir.TypeID]lir.TypeID
	arrayCache         map[lirArrayKey]lir.TypeID
	structCache        map[string]lir.TypeID
	structPhysFieldIdx map[goir.TypeID][]int
}

type lirArrayKey struct {
	elem lir.TypeID
	n    int64
}

func newTypeLowerer(pkg *goir.Package, cgu *lir.CGU, spec *target.Spec) *typeLowerer {
	ws := pkg.WordSize()
	as := cgu.AddrSize
	i64Align := ws
	if spec != nil && spec.Info().I64Align > 0 {
		i64Align = spec.Info().I64Align
	}

	tl := &typeLowerer{
		pkg:                pkg,
		cgu:                cgu,
		wordSize:           ws,
		addrSize:           as,
		i64Align:           i64Align,
		memCache:           make(map[goir.TypeID]lir.TypeID, pkg.NumTypes()),
		ssaCache:           make(map[goir.TypeID]lir.TypeID, pkg.NumTypes()),
		arrayCache:         make(map[lirArrayKey]lir.TypeID),
		structCache:        make(map[string]lir.TypeID),
		structPhysFieldIdx: make(map[goir.TypeID][]int),
	}

	tl.voidT = cgu.AddType(lir.PhysVoid, 0, 1)
	tl.i1T = cgu.AddType(lir.PhysI1, 1, 1)
	tl.i8T = cgu.AddType(lir.PhysI8, 1, 1)
	tl.i16T = cgu.AddType(lir.PhysI16, 2, 2)
	tl.i32T = cgu.AddType(lir.PhysI32, 4, 4)
	tl.i64T = cgu.AddType(lir.PhysI64, 8, i64Align)
	tl.f32T = cgu.AddType(lir.PhysF32, 4, 4)
	tl.f64T = cgu.AddType(lir.PhysF64, 8, i64Align)
	tl.ptrT = cgu.AddType(lir.PhysPtr, as, as)
	if ws == 8 {
		tl.wordT = tl.i64T
	} else {
		tl.wordT = tl.i32T
	}
	if ws == 8 && as == 4 {
		// Official Go Wasm32 model: 8-byte Go pointer slot storing 4-byte address + 4B pad.
		tl.goPtrMemT = cgu.AddStructType(8, 8, false, tl.ptrT, tl.i32T)
		tl.ifaceHdrT = cgu.AddStructType(16, 8, false, tl.ptrT, tl.i32T, tl.ptrT, tl.i32T)
		tl.ifaceDataFieldIdx = 2
	} else {
		tl.goPtrMemT = tl.ptrT
		tl.ifaceHdrT = cgu.AddStructType(2*ws, ws, false, tl.ptrT, tl.ptrT)
		tl.ifaceDataFieldIdx = 1
	}
	tl.strHdrT = cgu.AddStructType(2*ws, ws, false, tl.ptrT, tl.wordT)
	tl.sliceHdrT = cgu.AddStructType(3*ws, ws, false, tl.ptrT, tl.wordT, tl.wordT)
	tl.complex64T = cgu.AddStructType(8, 4, false, tl.f32T, tl.f32T)
	tl.complex128T = cgu.AddStructType(16, i64Align, false, tl.f64T, tl.f64T)
	tl.mapAccess2RetT = cgu.AddStructType(alignUp(as+1, as), as, false, tl.ptrT, tl.i1T)
	return tl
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

// isLargeAggregate reports whether t is an array or struct whose byte size
// exceeds MaxScalarAggregateBytes and therefore MUST be lowered strictly by
// address (OpStackAlloc, OpGEP/OpFieldPtr, OpMemcpy/OpMemmove/OpMemset, sret/byval).
func isLargeAggregate(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeArray, goir.TypeStruct:
		return t.Size() > MaxScalarAggregateBytes
	}
	return false
}

// shadowHeaderSize returns the byte size of gc.ShadowFrame header
// ({Prev *ShadowFrame, NSlots uint32, NRanges uint32}) for the target.
func (tl *typeLowerer) shadowHeaderSize() int64 {
	return tl.wordSize + 8
}

// shadowSlotOffset returns the byte offset of pointer slot index s inside a
// gc.ShadowFrame allocated on stack.
func (tl *typeLowerer) shadowSlotOffset(slot int32) int64 {
	return tl.shadowHeaderSize() + int64(slot)*tl.wordSize
}

// itabFunOffset returns the byte offset of abi.ITab.Fun[0] for the target
// (matching reflectdata's abi.ITab layout: alignUp(2*wordSize+4, wordSize)).
func (tl *typeLowerer) itabFunOffset() int64 {
	return alignUp(2*tl.wordSize+4, tl.wordSize)
}

// lowerMemType lowers a GoIR type to its physical in-memory layout type.
func (tl *typeLowerer) lowerMemType(tid goir.TypeID) (lir.TypeID, error) {
	if uint64(tid) >= uint64(tl.pkg.NumTypes()) {
		return 0, fmt.Errorf("lower: invalid goir.TypeID %d", tid)
	}
	if phys, ok := tl.memCache[tid]; ok {
		return phys, nil
	}
	t := tl.pkg.Type(tid)
	if !t.IsComplete() {
		return 0, fmt.Errorf("lower: incomplete goir type %q (TypeID %d)", t.Name(), tid)
	}

	var phys lir.TypeID
	var err error
	switch t.Kind() {
	case goir.TypeVoid:
		phys = tl.voidT
	case goir.TypeBool:
		phys = tl.i1T
	case goir.TypeInt8, goir.TypeUint8:
		phys = tl.i8T
	case goir.TypeInt16, goir.TypeUint16:
		phys = tl.i16T
	case goir.TypeInt32, goir.TypeUint32:
		phys = tl.i32T
	case goir.TypeInt64, goir.TypeUint64:
		phys = tl.i64T
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		phys = tl.wordT
	case goir.TypeFloat32:
		phys = tl.f32T
	case goir.TypeFloat64:
		phys = tl.f64T
	case goir.TypeComplex64:
		phys = tl.complex64T
	case goir.TypeComplex128:
		phys = tl.complex128T
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan:
		phys = tl.goPtrMemT
	case goir.TypeFunc:
		if t.IsNativeFunc() {
			phys = tl.ptrT
		} else {
			// Go funcval is a single word (*runtime.funcval) in Go ABI.
			phys = tl.goPtrMemT
		}
	case goir.TypeString:
		phys = tl.strHdrT
	case goir.TypeSlice:
		phys = tl.sliceHdrT
	case goir.TypeInterface:
		phys = tl.ifaceHdrT
	case goir.TypeArray:
		var elem lir.TypeID
		if elem, err = tl.lowerMemType(t.Elem().ID()); err == nil {
			phys = tl.internArrayType(elem, t.ArrayLen())
		}
	case goir.TypeVector:
		var elem lir.TypeID
		if elem, err = tl.lowerSSAType(t.Elem().ID()); err == nil {
			phys = tl.cgu.AddVecType(elem, t.ArrayLen())
		}
	case goir.TypeStruct:
		phys, err = tl.lowerStructMemType(t)
	default:
		err = fmt.Errorf("lower: unsupported goir type kind %s (TypeID %d)", t.Kind(), tid)
	}
	if err != nil {
		return 0, err
	}
	tl.memCache[tid] = phys
	return phys, nil
}

// lowerSSAType lowers a GoIR type to its physical SSA value type.
// Large aggregates (> MaxScalarAggregateBytes) ALWAYS lower to PhysPtr so no
// oversized PhysArray/PhysStruct is ever materialized as an SSA value.
func (tl *typeLowerer) lowerSSAType(tid goir.TypeID) (lir.TypeID, error) {
	if uint64(tid) >= uint64(tl.pkg.NumTypes()) {
		return 0, fmt.Errorf("lower: invalid goir.TypeID %d", tid)
	}
	if phys, ok := tl.ssaCache[tid]; ok {
		return phys, nil
	}
	t := tl.pkg.Type(tid)
	if !t.IsComplete() {
		return 0, fmt.Errorf("lower: incomplete goir type %q (TypeID %d)", t.Name(), tid)
	}

	var phys lir.TypeID
	var err error
	switch t.Kind() {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan, goir.TypeFunc:
		phys = tl.ptrT
	default:
		if isLargeAggregate(t) {
			phys = tl.ptrT
		} else {
			phys, err = tl.lowerMemType(tid)
		}
	}
	if err != nil {
		return 0, err
	}
	tl.ssaCache[tid] = phys
	return phys, nil
}

func (tl *typeLowerer) internArrayType(elem lir.TypeID, n int64) lir.TypeID {
	key := lirArrayKey{elem: elem, n: n}
	if id, ok := tl.arrayCache[key]; ok {
		return id
	}
	id := tl.cgu.AddArrayType(elem, n)
	tl.arrayCache[key] = id
	return id
}

func (tl *typeLowerer) internStructType(size, align int64, packed bool, fields ...lir.TypeID) lir.TypeID {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d:%d:%v:", size, align, packed)
	for i, fid := range fields {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", fid)
	}
	key := sb.String()
	if id, ok := tl.structCache[key]; ok {
		return id
	}
	id := tl.cgu.AddStructType(size, align, packed, fields...)
	tl.structCache[key] = id
	return id
}

func (tl *typeLowerer) lowerStructMemType(t goir.Type) (lir.TypeID, error) {
	align := max(t.Align(), 1)
	if t.NumFields() == 0 {
		return tl.internStructType(t.Size(), align, false), nil
	}
	fields := make([]lir.TypeID, t.NumFields())
	physIdx := make([]int, t.NumFields())
	naturalOK := !t.HasHostLayout()
	var natOff, maxFA int64 = 0, 1
	for i := range t.NumFields() {
		f := t.Field(i)
		ftID, err := tl.lowerMemType(f.TypeID)
		if err != nil {
			return 0, err
		}
		fields[i] = ftID
		physIdx[i] = i
		ft := tl.cgu.Type(ftID)
		fa := max(ft.Align(), 1)
		maxFA = max(maxFA, fa)
		aligned := alignUp(natOff, fa)
		if aligned != f.Offset {
			naturalOK = false
		}
		natOff = aligned + ft.Size()
	}
	if naturalOK && align >= maxFA && alignUp(natOff, align) <= t.Size() && t.Size()%align == 0 {
		tl.structPhysFieldIdx[t.ID()] = physIdx
		return tl.internStructType(t.Size(), align, false, fields...), nil
	}

	packed := make([]lir.TypeID, 0, len(fields)*2)
	var curOff int64
	for i := range t.NumFields() {
		f := t.Field(i)
		if f.Offset > curOff {
			packed = append(packed, tl.internArrayType(tl.i8T, f.Offset-curOff))
			curOff = f.Offset
		}
		physIdx[i] = len(packed)
		packed = append(packed, fields[i])
		curOff += tl.cgu.Type(fields[i]).Size()
	}
	if t.Size() > curOff {
		packed = append(packed, tl.internArrayType(tl.i8T, t.Size()-curOff))
	}
	tl.structPhysFieldIdx[t.ID()] = physIdx
	return tl.internStructType(t.Size(), align, true, packed...), nil
}

// loweredSig describes the physical LIR calling signature derived from a GoIR
// signature or call site, accounting for large-aggregate ByVal and SRet lowering.
// Per LLVM IR rules, at most one ParamSRet exists, it is ALWAYS placed at
// physical parameter index 0 with ByValSize equal to the packed return buffer
// size, and the LLVM function returns void whenever hasSRet is true.
type loweredSig struct {
	sig              lir.FuncSig
	paramOffset      int // 1 when hasSRet (ParamSRet at index 0), else 0
	paramIsByVal     []bool
	hasSRet          bool
	sretSize         int64
	sretAlign        int64
	sretResultOffset []int64 // Go result idx -> byte offset inside sret buffer
	multiRetStruct   lir.TypeID
}

func (ls loweredSig) hasByVal() bool {
	for _, b := range ls.paramIsByVal {
		if b {
			return true
		}
	}
	return false
}

func (ls loweredSig) needsCallSig() bool {
	return ls.hasSRet || ls.hasByVal() || ls.sig.CallConv != lir.CCGo
}

func (tl *typeLowerer) lowerFuncSig(sigType goir.Type, esc ipa.EscapeSummary, defaultCC directive.CallConv) (loweredSig, error) {
	if !sigType.Valid() || sigType.Kind() != goir.TypeFunc {
		return loweredSig{}, fmt.Errorf("lower: expected TypeFunc signature, got %s", sigType)
	}
	params := make([]goir.Type, sigType.NumParams())
	for i := range params {
		params[i] = sigType.Param(i)
	}
	results := make([]goir.Type, sigType.NumResults())
	for i := range results {
		results[i] = sigType.Result(i)
	}
	cc := sigType.CallConv()
	if cc == directive.CallConvGo && defaultCC != directive.CallConvGo {
		cc = defaultCC
	}
	ls, err := tl.lowerCallSig(params, results, cc, sigType.IsVariadic() && cc == directive.CallConvCdecl)
	if err != nil {
		return loweredSig{}, err
	}
	if esc.Known() {
		for i := range len(params) {
			pi := i + ls.paramOffset
			if ls.sig.Params[pi].TypeID == tl.ptrT {
				if !esc.ParamEscapes(i) {
					ls.sig.Params[pi].Attr |= lir.ParamNoCapture
				}
				if esc.ParamReadOnly(i) {
					ls.sig.Params[pi].Attr |= lir.ParamReadOnly
				}
			}
		}
	}
	return ls, nil
}

func (tl *typeLowerer) lowerCallSig(paramTypes, resTypes []goir.Type, cc directive.CallConv, variadic bool) (loweredSig, error) {
	ls := loweredSig{
		sig: lir.FuncSig{
			CallConv: lowerCallConv(cc),
			Variadic: variadic && cc == directive.CallConvCdecl,
			Params:   make([]lir.ParamSpec, 0, len(paramTypes)+1),
			Results:  make([]lir.TypeID, 0, len(resTypes)),
		},
		paramIsByVal: make([]bool, len(paramTypes)),
	}

	// Determine whether results can be returned directly in registers/tuple or
	// must be packed into a single LLVM-compliant sret buffer at param index 0.
	// LLVM requires at most one sret parameter at index 0 and a void return type.
	useSRet := false
	var physRes []lir.TypeID
	var retTupleOff int64
	var retTupleMaxAlign int64 = 1
	if len(resTypes) > 0 {
		physRes = make([]lir.TypeID, len(resTypes))
		for i, rt := range resTypes {
			if isLargeAggregate(rt) {
				useSRet = true
				break
			}
			physT, err := tl.lowerSSAType(rt.ID())
			if err != nil {
				return loweredSig{}, err
			}
			physRes[i] = physT
			pt := tl.cgu.Type(physT)
			fa := max(pt.Align(), 1)
			retTupleMaxAlign = max(retTupleMaxAlign, fa)
			retTupleOff = alignUp(retTupleOff, fa) + pt.Size()
		}
		if !useSRet && len(resTypes) >= 2 && alignUp(retTupleOff, retTupleMaxAlign) > MaxScalarAggregateBytes {
			useSRet = true
		}
	}

	if useSRet {
		ls.hasSRet = true
		ls.paramOffset = 1
		ls.sretResultOffset = make([]int64, len(resTypes))
		var off int64
		var maxAlign int64 = 1
		for i, rt := range resTypes {
			fa := max(rt.Align(), 1)
			maxAlign = max(maxAlign, fa)
			off = alignUp(off, fa)
			ls.sretResultOffset[i] = off
			off += rt.Size()
		}
		ls.sretAlign = maxAlign
		ls.sretSize = max(alignUp(off, maxAlign), 1)
		ls.sig.Params = append(ls.sig.Params, lir.ParamSpec{
			TypeID:    tl.ptrT,
			Attr:      lir.ParamSRet,
			ByValSize: ls.sretSize,
		})
	} else if len(physRes) > 0 {
		ls.sig.Results = physRes
		if len(physRes) >= 2 {
			tupleSize := alignUp(retTupleOff, retTupleMaxAlign)
			ls.multiRetStruct = tl.cgu.AddStructType(tupleSize, retTupleMaxAlign, false, physRes...)
		}
	}

	for i, pt := range paramTypes {
		if isLargeAggregate(pt) {
			ls.paramIsByVal[i] = true
			ls.sig.Params = append(ls.sig.Params, lir.ParamSpec{
				TypeID:    tl.ptrT,
				Attr:      lir.ParamByVal,
				ByValSize: pt.Size(),
			})
			continue
		}
		physT, err := tl.lowerSSAType(pt.ID())
		if err != nil {
			return loweredSig{}, err
		}
		ls.sig.Params = append(ls.sig.Params, lir.ParamSpec{TypeID: physT})
	}

	return ls, nil
}

// ptrExtractPaths returns the OpSelectN field-index paths to extract every
// GC-traceable PhysPtr embedded inside an SSA value of Go type t.
//   - Direct pointer values return `[[]int{}]` (extract with 0 steps).
//   - Pointer-free values and by-address large aggregates return nil.
func (tl *typeLowerer) ptrExtractPaths(t goir.Type) [][]int {
	if !t.Valid() || !t.HasPointers() || isLargeAggregate(t) {
		return nil
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan:
		return [][]int{{}}
	case goir.TypeFunc:
		if t.IsNativeFunc() {
			return nil
		}
		return [][]int{{}}
	case goir.TypeString, goir.TypeSlice:
		return [][]int{{0}}
	case goir.TypeInterface:
		return [][]int{{tl.ifaceDataFieldIdx}}
	case goir.TypeStruct:
		// Ensure memType is lowered so structPhysFieldIdx is populated.
		if _, err := tl.lowerMemType(t.ID()); err != nil {
			return nil
		}
		physIdx := tl.structPhysFieldIdx[t.ID()]
		var out [][]int
		for i := range t.NumFields() {
			ft := t.FieldType(i)
			if !ft.HasPointers() {
				continue
			}
			fPhys := i
			if i < len(physIdx) {
				fPhys = physIdx[i]
			}
			// On Wasm32, a pointer field inside a struct has memType {ptr, i32},
			// so extracting field 0 yields PhysPtr.
			if tl.wordSize == 8 && tl.addrSize == 4 && isSingleGoPtrKind(ft) {
				out = append(out, []int{fPhys, 0})
				continue
			}
			sub := tl.ptrExtractPaths(ft)
			for _, sp := range sub {
				path := make([]int, 1+len(sp))
				path[0] = fPhys
				copy(path[1:], sp)
				out = append(out, path)
			}
		}
		return out
	case goir.TypeArray:
		elem := t.Elem()
		if !elem.HasPointers() || t.ArrayLen() <= 0 {
			return nil
		}
		var out [][]int
		for i := range int(t.ArrayLen()) {
			if tl.wordSize == 8 && tl.addrSize == 4 && isSingleGoPtrKind(elem) {
				out = append(out, []int{i, 0})
				continue
			}
			for _, sp := range tl.ptrExtractPaths(elem) {
				path := make([]int, 1+len(sp))
				path[0] = i
				copy(path[1:], sp)
				out = append(out, path)
			}
		}
		return out
	default:
		return nil
	}
}

func isSingleGoPtrKind(t goir.Type) bool {
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan:
		return true
	case goir.TypeFunc:
		return !t.IsNativeFunc()
	}
	return false
}

func isSignedIntKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64, goir.TypeInt:
		return true
	}
	return false
}

func isUnsignedIntKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		return true
	}
	return false
}

func isIntTypeKind(k goir.TypeKind) bool {
	return isSignedIntKind(k) || isUnsignedIntKind(k)
}

func isFloatTypeKind(k goir.TypeKind) bool {
	return k == goir.TypeFloat32 || k == goir.TypeFloat64
}

func intBitWidth(k goir.TypeKind, wordSize int64) int64 {
	switch k {
	case goir.TypeBool:
		return 1
	case goir.TypeInt8, goir.TypeUint8:
		return 8
	case goir.TypeInt16, goir.TypeUint16:
		return 16
	case goir.TypeInt32, goir.TypeUint32:
		return 32
	case goir.TypeInt64, goir.TypeUint64:
		return 64
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		return wordSize * 8
	default:
		return 0
	}
}

package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// typeLowerer adapts the shared Stage 6 typelayout.Mapper with call-signature,
// shadow-frame, and pointer-extraction helpers for internal/lower.
type typeLowerer struct {
	pkg       *goir.Package
	cgu       *lir.CGU
	tm        *typelayout.Mapper
	sfLayout  gc.ShadowFrameLayout
	wordSize  int64
	addrSize  int64
	i64Align  int64
	wordAlign int64
	ptrAlign  int64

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

	v16i8T   lir.TypeID
	v8i16T   lir.TypeID
	v4i32T   lir.TypeID
	v2i64T   lir.TypeID
	u64PairT lir.TypeID

	ifaceDataFieldIdx int
	strLenFieldIdx    int
	sliceLenFieldIdx  int
	sliceCapFieldIdx  int
}

func newTypeLowerer(pkg *goir.Package, cgu *lir.CGU, tm *typelayout.Mapper) *typeLowerer {
	return &typeLowerer{
		pkg:               pkg,
		cgu:               cgu,
		tm:                tm,
		sfLayout:          gc.ShadowFrameLayoutForTarget(tm.WordSize),
		wordSize:          tm.WordSize,
		addrSize:          tm.AddrSize,
		i64Align:          tm.I64Align,
		wordAlign:         tm.WordAlign,
		ptrAlign:          tm.PtrAlign,
		voidT:             tm.VoidT,
		i1T:               tm.I1T,
		i8T:               tm.I8T,
		i16T:              tm.I16T,
		i32T:              tm.I32T,
		i64T:              tm.I64T,
		f32T:              tm.F32T,
		f64T:              tm.F64T,
		ptrT:              tm.PtrT,
		wordT:             tm.WordT,
		goPtrMemT:         tm.GoPtrMemT,
		strHdrT:           tm.StrHdrT,
		sliceHdrT:         tm.SliceHdrT,
		ifaceHdrT:         tm.IfaceHdrT,
		complex64T:        tm.Complex64T,
		complex128T:       tm.Complex128T,
		mapAccess2RetT:    tm.MapAccess2RetT,
		ifaceDataFieldIdx: tm.IfaceDataFieldIdx,
		strLenFieldIdx:    tm.StrLenFieldIdx,
		sliceLenFieldIdx:  tm.SliceLenFieldIdx,
		sliceCapFieldIdx:  tm.SliceCapFieldIdx,
	}
}

func alignUp(v, align int64) int64 {
	return typelayout.AlignUp(v, align)
}

func (tl *typeLowerer) v16i8() lir.TypeID {
	if tl.v16i8T == 0 {
		tl.v16i8T = tl.cgu.AddVecType(tl.i8T, 16)
	}
	return tl.v16i8T
}

func (tl *typeLowerer) v8i16() lir.TypeID {
	if tl.v8i16T == 0 {
		tl.v8i16T = tl.cgu.AddVecType(tl.i16T, 8)
	}
	return tl.v8i16T
}

func (tl *typeLowerer) v4i32() lir.TypeID {
	if tl.v4i32T == 0 {
		tl.v4i32T = tl.cgu.AddVecType(tl.i32T, 4)
	}
	return tl.v4i32T
}

func (tl *typeLowerer) v2i64() lir.TypeID {
	if tl.v2i64T == 0 {
		tl.v2i64T = tl.cgu.AddVecType(tl.i64T, 2)
	}
	return tl.v2i64T
}

func (tl *typeLowerer) u64Pair() lir.TypeID {
	if tl.u64PairT == 0 {
		tl.u64PairT = tl.cgu.AddStructType(16, tl.i64Align, tl.cgu.LLVMWideAlign() > 0, tl.i64T, tl.i64T)
	}
	return tl.u64PairT
}

func lowerCallConv(cc directive.CallConv) lir.CallConv {
	return typelayout.LowerCallConv(cc)
}

func isLargeAggregate(t goir.Type) bool {
	return typelayout.IsLargeAggregate(t)
}

// shadowHeaderSize returns the byte size of gc.ShadowFrame header
// ({Prev *ShadowFrame, NSlots uint32, NRanges uint32}) for the target.
func (tl *typeLowerer) shadowHeaderSize() int64 {
	return tl.sfLayout.HeaderSize
}

// shadowSlotOffset returns the byte offset of pointer slot index s inside a
// gc.ShadowFrame allocated on stack.
func (tl *typeLowerer) shadowSlotOffset(slot int32) int64 {
	return tl.sfLayout.SlotOffset(slot)
}

// itabFunOffset returns the byte offset of abi.ITab.Fun[0] for the target
// (matching reflectdata's abi.ITab layout: alignUp(2*wordSize+4, wordSize)).
func (tl *typeLowerer) itabFunOffset() int64 {
	return alignUp(2*tl.wordSize+4, tl.wordSize)
}

func (tl *typeLowerer) lowerMemType(tid goir.TypeID) (lir.TypeID, error) {
	return tl.tm.LowerMemType(tid)
}

func (tl *typeLowerer) lowerSSAType(tid goir.TypeID) (lir.TypeID, error) {
	return tl.tm.LowerSSAType(tid)
}

func (tl *typeLowerer) internArrayType(elem lir.TypeID, n int64) lir.TypeID {
	return tl.tm.InternArrayType(elem, n)
}

func (tl *typeLowerer) internStructType(size, align int64, packed bool, fields ...lir.TypeID) lir.TypeID {
	return tl.tm.InternStructType(size, align, packed, fields...)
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
	multiRetPhysIdx  []int // Go result idx -> field idx in multiRetStruct
}

func (ls loweredSig) resultFieldIndex(i int) int {
	if i >= 0 && i < len(ls.multiRetPhysIdx) {
		return ls.multiRetPhysIdx[i]
	}
	return i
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
	return ls.hasSRet || ls.hasByVal() || ls.sig.CallConv.Spec().RequiresExplicitCallSig || ls.sig.Variadic
}

func (pl *pkgLowerer) funcEscape(sym string) ipa.EscapeSummary {
	if pl.pkg != nil {
		if df, ok := pl.pkg.DerivedFuncFacts(sym); ok {
			if df.HasEscape {
				return ipa.NewEscapeSummary(df.Escape)
			}
			return ipa.EscapeSummary{}
		}
	}
	if pl.facts != nil {
		return pl.facts.Func(sym).Escape()
	}
	return ipa.EscapeSummary{}
}

func (tl *typeLowerer) lowerGoFuncSig(sigType goir.Type, esc ipa.EscapeSummary) (loweredSig, error) {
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
	ls, err := tl.lowerCallSig(params, results, directive.CallConvGo, false)
	if err != nil {
		return loweredSig{}, err
	}
	if esc.Known() {
		for i := range len(params) {
			pi := i + ls.paramOffset
			if ls.sig.Params[pi].TypeID == tl.ptrT {
				if !esc.ParamEscapes(i) && !esc.ParamAliasesReturn(i) {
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
	ls, err := tl.lowerCallSig(params, results, cc, sigType.IsVariadic() && cc.SupportsNativeVariadic())
	if err != nil {
		return loweredSig{}, err
	}
	if esc.Known() && !cc.IsNative() {
		for i := range len(params) {
			pi := i + ls.paramOffset
			if ls.sig.Params[pi].TypeID == tl.ptrT {
				if !esc.ParamEscapes(i) && !esc.ParamAliasesReturn(i) {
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
	lirCC := lowerCallConv(cc)
	ls := loweredSig{
		sig: lir.FuncSig{
			CallConv: lirCC,
			Variadic: variadic && lirCC.Spec().SupportsVariadic,
			Params:   make([]lir.ParamSpec, 0, len(paramTypes)+1),
			Results:  make([]lir.TypeID, 0, len(resTypes)),
		},
		paramIsByVal: make([]bool, len(paramTypes)),
	}

	rl, err := tl.tm.PlanResultLayout(resTypes)
	if err != nil {
		return loweredSig{}, err
	}
	if rl.HasSRet {
		ls.hasSRet = true
		ls.paramOffset = 1
		ls.sretSize = rl.SRetSize
		ls.sretAlign = rl.SRetAlign
		ls.sretResultOffset = rl.SRetResultOffset
		ls.sig.Params = append(ls.sig.Params, rl.SRetSpec)
	} else {
		ls.sig.Results = rl.Results
		if cc.IsNative() {
			ls.sig.ResultSpecs = rl.ResultSpecs
		}
		ls.multiRetStruct = rl.MultiRetStruct
		ls.multiRetPhysIdx = rl.MultiRetPhysIdx
	}

	for i, pt := range paramTypes {
		ps, byVal, err := tl.tm.ParamSpecFor(pt)
		if err != nil {
			return loweredSig{}, err
		}
		ls.paramIsByVal[i] = byVal
		ls.sig.Params = append(ls.sig.Params, ps)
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
		memTID, err := tl.lowerMemType(t.ID())
		if err != nil {
			return nil
		}
		physIdx := tl.tm.StructPhysFieldIndices(t.ID())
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
			// On Wasm32/AVR, an ordinary Go pointer field inside a struct has
			// memType GoPtrMemT ({ptr, i32}/{ptr, i16}), whereas an AVR
			// HostLayout C pointer field is bare PhysPtr.
			if tl.fieldIsWrappedGoPtr(memTID, fPhys) {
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
			if tl.isWrappedGoPtrField(elem) {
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

// memAlign returns the target-safe load/store alignment for Go type t,
// clamping to i64Align on 16-bit targets (AVR) where HostLayout C pointer
// fields reside at 1-byte alignment.
func (tl *typeLowerer) memAlign(t goir.Type) int64 {
	al := max(t.Align(), 1)
	if tl.addrSize == 2 {
		return min(al, max(tl.i64Align, 1))
	}
	return al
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

// isWrappedGoPtrField reports whether a Go pointer field of type t is stored
// inside aggregates as the padded GoPtrMemT ({ptr, i32} on Wasm32) rather than
// a bare PhysPtr, requiring an extra OpSelectN index 0 to unwrap.
func (tl *typeLowerer) isWrappedGoPtrField(t goir.Type) bool {
	return tl.goPtrMemT != tl.ptrT && isSingleGoPtrKind(t)
}

// fieldIsWrappedGoPtr reports whether physical field idx of aggregate aggTID is
// a wrapped GoPtrMemT ({ptr, i32} on Wasm32) rather than a bare PhysPtr.
func (tl *typeLowerer) fieldIsWrappedGoPtr(aggTID lir.TypeID, idx int) bool {
	if tl.goPtrMemT == tl.ptrT || idx < 0 {
		return false
	}
	aggT := tl.cgu.Type(aggTID)
	switch aggT.Kind() {
	case lir.PhysStruct:
		return idx < aggT.NumFields() && aggT.FieldID(idx) == tl.goPtrMemT
	case lir.PhysArray:
		return int64(idx) < aggT.ArrayLen() && aggT.Elem().ID() == tl.goPtrMemT
	default:
		return false
	}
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

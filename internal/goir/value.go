package goir

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type valueData struct {
	id      ssa.ValueID
	blockID ssa.BlockID
	op      Op
	typeID  TypeID
	mem     ssa.ValueID // Explicit incoming memory token (NoValue for pure ops)
	argOff  uint32
	argLen  uint16
	flags   ValueFlags
	auxInt  int64
	auxSym  SymID
	auxType TypeID
	loc     SrcLoc
	inlSite int32 // 1-based index into funcData.inlSites (0 = not inlined)
	scope   int32 // 1-based index into funcData.scopes (0 = function body)
}

// Value is a value handle to one arena-allocated SSA instruction inside a Func
// or open FuncBuilder, addressed by (fn, ValueID) so saved handles never go
// stale when the instruction arena grows (mirroring cmd/compile/internal/ssa.Value).
// Read methods work on any valid Value; mutator methods (SetFlags, AddFlags,
// ClearFlags, SetArg, Rewrite, InsertBefore, InsertMemAfter) require an open
// uncommitted FuncBuilder and panic on committed/frozen Func handles.
type Value struct {
	fn *funcData
	id ssa.ValueID
}

func (v Value) rec() *valueData { return &v.fn.values[v.id] }

func (v Value) Valid() bool {
	return v.fn != nil && v.id != ssa.NoValue && uint64(v.id) < uint64(len(v.fn.values))
}
func (v Value) ID() ssa.ValueID      { return v.id }
func (v Value) BlockID() ssa.BlockID { return v.rec().blockID }
func (v Value) Block() Block         { return Block{fn: v.fn, id: v.rec().blockID} }
func (v Value) Op() Op               { return v.rec().op }
func (v Value) TypeID() TypeID       { return v.rec().typeID }
func (v Value) Type() Type           { return v.fn.pkg.Type(v.rec().typeID) }
func (v Value) MemoryArg() ssa.ValueID {
	return v.rec().mem
}
func (v Value) NumArgs() int { return int(v.rec().argLen) }
func (v Value) ArgID(i int) ssa.ValueID {
	vd := v.rec()
	return v.fn.args[vd.argOff : vd.argOff+uint32(vd.argLen)][i]
}
func (v Value) Arg(i int) Value           { return Value{fn: v.fn, id: v.ArgID(i)} }
func (v Value) Flags() ValueFlags         { return v.rec().flags }
func (v Value) HasFlag(f ValueFlags) bool { return v.rec().flags&f != 0 }
func (v Value) AuxInt() int64             { return v.rec().auxInt }
func (v Value) AuxSym() SymID             { return v.rec().auxSym }
func (v Value) AuxType() TypeID           { return v.rec().auxType }

// AuxTypeHandle resolves v.AuxType() against v's owning Package when non-zero
// and in range.
func (v Value) AuxTypeHandle() (Type, bool) {
	if !v.Valid() || v.fn.pkg == nil {
		return Type{}, false
	}
	id := v.rec().auxType
	if id == 0 || !v.fn.pkg.validTypeID(id) {
		return Type{}, false
	}
	return v.fn.pkg.Type(id), true
}
func (v Value) IsPure() bool     { return v.rec().mem == ssa.NoValue }
func (v Value) IsMemory() bool   { return v.Valid() && v.Type().IsMemory() }
func (v Value) IsNoScan() bool   { return v.HasFlag(FlagNoScan) }
func (v Value) IsInBounds() bool { return v.HasFlag(FlagInBounds) }
func (v Value) UsesDStack() bool { return v.HasFlag(FlagDStack) }
func (v Value) SymName() string  { return v.fn.pkg.Symbol(v.rec().auxSym) }

func (v Value) builder() *FuncBuilder {
	requireOpenRecord(v.fn)
	if !v.Valid() {
		panic("goir: invalid Value handle")
	}
	return &FuncBuilder{rec: v.fn}
}

// SetFlags replaces the ValueFlags bitmask on v (requires open FuncBuilder).
func (v Value) SetFlags(flags ValueFlags) {
	v.builder().rec.values[v.id].flags = flags
}

// AddFlags sets additional ValueFlags bits on v (requires open FuncBuilder).
func (v Value) AddFlags(flags ValueFlags) {
	v.builder().rec.values[v.id].flags |= flags
}

// ClearFlags clears ValueFlags bits on v (requires open FuncBuilder).
func (v Value) ClearFlags(flags ValueFlags) {
	v.builder().rec.values[v.id].flags &^= flags
}

// SetArg replaces the argIdx-th operand of v in place (requires open FuncBuilder).
func (v Value) SetArg(argIdx int, newArg ssa.ValueID) {
	v.builder().setArg(v.id, argIdx, newArg)
}

// Rewrite mutates v's opcode and optional auxSym (and replaces operands when
// replaceArgs is true) in place (requires open FuncBuilder).
func (v Value) Rewrite(op Op, auxSym SymID, replaceArgs bool, args ...ssa.ValueID) {
	v.builder().rewriteOp(v.id, op, auxSym, replaceArgs, args...)
}

// InsertBefore inserts a pure (non-memory) SSA instruction immediately before v
// in v's basic block and returns its Value handle (requires open FuncBuilder).
func (v Value) InsertBefore(op Op, typeID TypeID, auxInt int64, auxSym SymID, auxType TypeID, args ...ssa.ValueID) Value {
	return Value{fn: v.fn, id: v.builder().insertOpBefore(v.id, op, typeID, auxInt, auxSym, auxType, args...)}
}

// InsertMemAfter inserts a void TypeMem-producing instruction immediately after
// memory token v, rewiring all existing memory consumers and memory Phis of v
// to the newly inserted token, and returns its Value handle (requires open FuncBuilder).
func (v Value) InsertMemAfter(op Op, auxInt int64, auxSym SymID, auxType TypeID, args ...ssa.ValueID) Value {
	return Value{fn: v.fn, id: v.builder().insertMemOpAfter(v.id, op, auxInt, auxSym, auxType, args...)}
}

func (v Value) String() string {
	if !v.Valid() {
		return "v?"
	}
	return v.id.String()
}

// IsStaticBoxedConcreteMakeIface reports whether v is a concrete OpMakeIface
// lowered directly to a read-only static symbol (zero-sized runtime.gcZeroBase
// or deduplicated immutable constant box in rodata) with zero heap allocation,
// zero stack box slot, and zero runtime.convT call.
func IsStaticBoxedConcreteMakeIface(v Value) bool {
	if !v.Valid() || v.Op() != OpMakeIface {
		return false
	}
	srcT, ok := v.AuxTypeHandle()
	if !ok && v.NumArgs() >= 1 {
		srcT = v.Arg(0).Type()
	}
	if !srcT.Valid() || srcT.Kind() == TypeInterface || IsDirectIface(srcT) {
		return false
	}
	sz := srcT.Size()
	if sz == 0 {
		return true
	}
	if v.NumArgs() < 1 {
		return false
	}
	arg := v.Arg(0)
	if !arg.Valid() || arg.Type().Size() != sz {
		return false
	}
	k := srcT.Kind()
	switch arg.Op() {
	case OpConstInt:
		return k >= TypeBool && k <= TypeUintptr && (sz == 1 || sz == 2 || sz == 4 || sz == 8)
	case OpConstFloat:
		return (k == TypeFloat32 && sz == 4) || (k == TypeFloat64 && sz == 8)
	case OpConstString:
		return k == TypeString && sz == 2*v.fn.pkg.wordSize
	case OpConstZero, OpConstNil:
		return sz > 0 && sz <= 64
	default:
		return false
	}
}

// IsZeroAllocClosure reports whether v is an OpMakeClosure whose captured
// environment occupies zero bytes (no captured arguments, or every captured
// argument has zero size such as empty struct{} / [0]T method values).
// LIR lowering emits such closures directly as the static read-only `$fval`
// descriptor with zero stack slot, zero heap allocation, and no safepoint.
func IsZeroAllocClosure(v Value) bool {
	if !v.Valid() || v.Op() != OpMakeClosure {
		return false
	}
	for i := range v.NumArgs() {
		if v.Arg(i).Type().Size() != 0 {
			return false
		}
	}
	return true
}

// IsLocalSafepointValue reports whether v is a local GC safepoint instruction
// independent of callee summaries (canonical classifier shared by GoIR
// summary building and opt derived-fact analysis).
func IsLocalSafepointValue(v Value) bool {
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case OpMakeClosure:
		return !IsZeroAllocClosure(v)
	case OpHeapAlloc, OpSliceMake, OpSliceAppend, OpStringConcat,
		OpMapMake, OpMapAssign, OpMapDelete, OpMapClear, OpMapIterInit, OpMapIterNext,
		OpTypeAssert,
		OpChanMake, OpChanSend, OpChanRecv, OpChanSelect, OpChanClose,
		OpGoSpawn, OpDeferPush, OpDeferRun, OpPanic, OpRecover,
		OpPreemptCheck, OpCoroAllocFrame, OpCoroSuspend:
		return true
	case OpMakeIface:
		// Zero-sized and compile-time constant concrete values box directly
		// to static read-only data with zero runtime.convT calls.
		return !IsStaticBoxedConcreteMakeIface(v)
	case OpMapLookup:
		// Read-only fast{str,64,32} SwissMap lookups never allocate, trigger GC,
		// or execute user code. Generic map lookups (including >128-byte keys or
		// values such as map[string][200]byte) lower to runtime.mapaccess{1,2}
		// and remain safepoints because they may invoke mapKeyError / typ.Hasher /
		// typ.Key.Equal.
		if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeMap {
			return !IsFastNoUnwindMapLookup(v.Arg(0).Type())
		}
		return true
	case OpConvert:
		return IsTupleWithTrailingMem(v.Type())
	case OpForeignCall:
		return !v.HasFlag(FlagNonBlock)
	case OpIntrinsic:
		name := v.SymName()
		return name == "print" || name == "println" || name == "llgointernal.syscall"
	default:
		return false
	}
}

// IsFastNoUnwindMapLookup reports whether a Go map lookup on mapT lowers to
// one of the panic-free fast SwissMap helpers (runtime.mapaccess{1,2}_faststr,
// _fast64, or _fast32). Shared directly by lower.classifyMapKey, safepoint
// classification, IPA summary building, and pure-leaf checks so every pass
// agrees on which map lookups are panic-free and non-safepoint (generic
// lookups such as map[[2]int]int or map[string][200]byte remain unwindable).
func IsFastNoUnwindMapLookup(mapT Type) bool {
	if !mapT.Valid() || mapT.Kind() != TypeMap {
		return false
	}
	kt := mapT.Key()
	et := mapT.Elem()
	const mapMaxDirectBytes int64 = 128
	ws := mapT.pkg.WordSize()
	if !kt.Valid() || kt.Size() > mapMaxDirectBytes || kt.Align() > ws ||
		(et.Valid() && (et.Size() > mapMaxDirectBytes || et.Align() > ws)) {
		return false
	}
	switch kt.Kind() {
	case TypeString, TypeInt64, TypeUint64, TypeInt32, TypeUint32, TypeInt, TypeUint, TypeUintptr:
		return true
	default:
		return false
	}
}

// IsLocalPanicValue reports whether v can locally trigger a runtime panic/unwind
// without invoking a user callee (bounds checks, nil checks, integer divide or
// remainder, signed shifts, slice-to-array or rune-string conversions, string
// concatenation, panicking map/slice/chan ops, explicit panic, or type
// assertions). Shared by IPA summary building and specialization passes
// so panicking leaf functions are never marked IsPureLeaf / FlagNoUnwind.
func IsLocalPanicValue(v Value) bool {
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case OpPanic, OpDeferPush, OpDeferRun, OpRecover, OpTypeAssert,
		OpStringConcat, OpSliceAppend, OpMapMake, OpMapAssign, OpMapDelete, OpMapClear:
		return true
	case OpMapLookup:
		if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeMap {
			return !IsFastNoUnwindMapLookup(v.Arg(0).Type())
		}
		return false
	case OpBoundsCheck, OpSliceBoundsCheck:
		return !v.HasFlag(FlagInBounds)
	case OpNilCheck:
		return !v.HasFlag(FlagNonNil)
	case OpIntrinsic:
		name := v.SymName()
		return name == "unsafe.Slice" || name == "unsafe.String"
	case OpCall:
		return rtcontract.IntrinsicMayPanic(v.SymName())
	case OpDiv, OpRem, OpShl, OpShr, OpConvert, OpCmpEQ, OpCmpNE:
		var arg0T, arg1T Type
		var arg0IsNil, hasArg1, arg1IsNil, arg1IsConst bool
		var arg1Const int64
		if v.NumArgs() >= 1 {
			a0 := v.Arg(0)
			arg0T = a0.Type()
			arg0IsNil = a0.Op() == OpConstNil || a0.Op() == OpConstZero
		}
		if v.NumArgs() >= 2 {
			hasArg1 = true
			a1 := v.Arg(1)
			arg1T = a1.Type()
			arg1IsNil = a1.Op() == OpConstNil || a1.Op() == OpConstZero
			if a1.Op() == OpConstInt {
				arg1IsConst = true
				arg1Const = a1.AuxInt()
			}
		}
		return isLocalPanicPureOp(v.Op(), v.Type(), arg0T, arg0IsNil, hasArg1, arg1T, arg1IsNil, arg1IsConst, arg1Const)
	default:
		return false
	}
}

func typeEqMayPanic(t Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case TypeInterface:
		return true
	case TypeArray, TypeVector:
		return t.ArrayLen() > 0 && typeEqMayPanic(t.Elem())
	case TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" && typeEqMayPanic(t.FieldType(i)) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// isLocalPanicPureOp is the single canonical local-panic predicate for
// otherwise-pure value operations (integer div/rem, signed shift counts,
// slice-to-array conversions, and interface/composite equality), shared between
// GoIR dead-value pruning (build_ssa.go) and IsLocalPanicValue.
func isLocalPanicPureOp(
	op Op,
	dstT, arg0T Type,
	arg0IsNil bool,
	hasArg1 bool,
	arg1T Type,
	arg1IsNil bool,
	arg1IsConst bool,
	arg1Const int64,
) bool {
	switch op {
	case OpDiv, OpRem:
		if isIntKind(dstT.Kind()) {
			if hasArg1 && arg1IsConst {
				return !constIntNonZeroForType(arg1Const, dstT)
			}
			return true
		}
		return false
	case OpShl, OpShr:
		if hasArg1 && isSignedIntKind(arg1T.Kind()) {
			if arg1IsConst {
				return signExtendIntForType(arg1Const, arg1T) < 0
			}
			return true
		}
		return false
	case OpConvert:
		if dstT.Valid() && dstT.IsTuple() && dstT.NumTupleElems() > 0 {
			dstT = dstT.TupleElem(0)
		}
		if arg0T.Valid() && arg0T.Kind() == TypeSlice {
			if dstT.Kind() == TypeArray && dstT.ArrayLen() > 0 {
				return true
			}
			if dstT.Kind() == TypePointer && dstT.Elem().Kind() == TypeArray && dstT.Elem().ArrayLen() > 0 {
				return true
			}
			if dstT.Kind() == TypeString && arg0T.Elem().Kind() == TypeInt32 {
				return true
			}
		}
		if arg0T.Valid() && arg0T.Kind() == TypeString &&
			dstT.Valid() && dstT.Kind() == TypeSlice && dstT.Elem().Kind() == TypeInt32 {
			return true
		}
		return false
	case OpCmpEQ, OpCmpNE:
		if !arg0T.Valid() {
			return false
		}
		if arg0T.Kind() == TypeInterface {
			return !arg0IsNil && !arg1IsNil
		}
		return typeEqMayPanic(arg0T)
	default:
		return false
	}
}

func intTypeBitWidth(t Type) int64 {
	if sz := t.Size(); sz > 0 && sz <= 8 {
		return sz * 8
	}
	return 64
}

func constIntNonZeroForType(val int64, t Type) bool {
	w := intTypeBitWidth(t)
	if w >= 64 {
		return val != 0
	}
	mask := (uint64(1) << uint(w)) - 1
	return (uint64(val) & mask) != 0
}

func signExtendIntForType(val int64, t Type) int64 {
	w := intTypeBitWidth(t)
	if w <= 0 || w >= 64 {
		return val
	}
	shift := uint(64 - w)
	return (val << shift) >> shift
}

// LongString formats v in cmd/compile/internal/ssa style:
// `v3 = Call <(int64,mem)> [pkg.Read] v1 v2`.
func (v Value) LongString() string {
	if !v.Valid() {
		return "<invalid value>"
	}
	vd := v.rec()
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s = %s <%s>", v.id, vd.op, v.Type())
	switch vd.op {
	case OpParam, OpConstInt, OpConstFloat, OpFieldAddr, OpSelectN, OpCoroAllocFrame, OpCoroSuspend:
		fmt.Fprintf(&sb, " [%d]", vd.auxInt)
	case OpCall, OpIfaceCall, OpForeignCall, OpGlobalAddr, OpFuncAddr, OpConstString, OpMakeClosure, OpDeferPush, OpGoSpawn, OpLLVMIntrinsic, OpIntrinsic:
		if v.fn.pkg.validSymID(vd.auxSym) {
			fmt.Fprintf(&sb, " [%s]", v.SymName())
		}
	case OpAlloc, OpHeapAlloc, OpConvert, OpSliceMake, OpMapMake, OpChanMake, OpMakeIface, OpTypeAssert:
		if v.fn.pkg.validTypeID(vd.auxType) {
			fmt.Fprintf(&sb, " [%s]", v.fn.pkg.Type(vd.auxType))
		}
	}
	for i := range v.NumArgs() {
		fmt.Fprintf(&sb, " %s", v.ArgID(i))
	}
	if vd.mem != ssa.NoValue {
		fmt.Fprintf(&sb, " %s", vd.mem)
	}
	return sb.String()
}

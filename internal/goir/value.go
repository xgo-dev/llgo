package goir

import (
	"fmt"
	"go/token"
	"strings"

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
	pos     token.Pos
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
func (v Value) Pos() token.Pos   { return v.rec().pos }
func (v Value) IsPure() bool     { return v.rec().mem == ssa.NoValue }
func (v Value) IsMemory() bool   { return v.Valid() && v.Type().IsMemory() }
func (v Value) IsNoScan() bool   { return v.HasFlag(FlagNoScan) }
func (v Value) IsInBounds() bool { return v.HasFlag(FlagInBounds) }
func (v Value) IsNonNil() bool   { return v.HasFlag(FlagNonNil) }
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

// IsLocalSafepointValue reports whether v is a local GC safepoint instruction
// independent of callee summaries (canonical classifier shared by Stage 2
// summary building and Stage 4 derived-fact analysis).
func IsLocalSafepointValue(v Value) bool {
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case OpMakeClosure, OpHeapAlloc, OpSliceMake, OpSliceAppend, OpStringConcat,
		OpMapMake, OpMapAssign, OpMapDelete, OpMapClear, OpMapIterInit, OpMapIterNext,
		OpMakeIface, OpTypeAssert,
		OpChanMake, OpChanSend, OpChanRecv, OpChanSelect, OpChanClose,
		OpGoSpawn, OpDeferPush, OpDeferRun, OpPanic, OpRecover,
		OpPreemptCheck, OpCoroAllocFrame, OpCoroSuspend, OpPyCall:
		return true
	case OpMapLookup:
		// Read-only fast{str,64,32} SwissMap lookups never allocate, trigger GC,
		// or execute user code. Generic map lookups remain safepoints because
		// they may invoke mapKeyError / typ.Hasher / typ.Key.Equal.
		if v.NumArgs() >= 2 {
			switch v.Arg(1).Type().Kind() {
			case TypeString, TypeInt64, TypeUint64, TypeInt32, TypeUint32, TypeInt, TypeUint, TypeUintptr:
				return false
			}
		}
		return true
	case OpConvert:
		return isTupleWithTrailingMem(v.Type())
	case OpForeignCall:
		return !v.HasFlag(FlagNonBlock)
	case OpIntrinsic:
		name := v.SymName()
		return name == "print" || name == "println" || name == "llgo.syscall"
	default:
		return false
	}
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
	case OpCall, OpIfaceCall, OpForeignCall, OpPyCall, OpGlobalAddr, OpFuncAddr, OpConstString, OpMakeClosure, OpDeferPush, OpGoSpawn, OpLLVMIntrinsic, OpIntrinsic:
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

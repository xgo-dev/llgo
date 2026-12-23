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

// Value is an immutable, read-only value handle to one arena-allocated SSA
// instruction inside a Func (mirroring cmd/compile/internal/ssa.Value).
type Value struct {
	rec *valueData
	fn  *funcData
}

func (v Value) Valid() bool          { return v.rec != nil && v.fn != nil }
func (v Value) ID() ssa.ValueID      { return v.rec.id }
func (v Value) BlockID() ssa.BlockID { return v.rec.blockID }
func (v Value) Op() Op               { return v.rec.op }
func (v Value) TypeID() TypeID       { return v.rec.typeID }
func (v Value) Type() Type           { return v.fn.pkg.Type(v.rec.typeID) }
func (v Value) MemoryArg() ssa.ValueID {
	return v.rec.mem
}
func (v Value) NumArgs() int { return int(v.rec.argLen) }
func (v Value) ArgID(i int) ssa.ValueID {
	return v.fn.args[v.rec.argOff : v.rec.argOff+uint32(v.rec.argLen)][i]
}
func (v Value) Arg(i int) Value           { return Value{rec: &v.fn.values[v.ArgID(i)], fn: v.fn} }
func (v Value) HasFlag(f ValueFlags) bool { return v.rec.flags&f != 0 }
func (v Value) AuxInt() int64             { return v.rec.auxInt }
func (v Value) AuxSym() SymID             { return v.rec.auxSym }
func (v Value) AuxType() TypeID           { return v.rec.auxType }
func (v Value) Pos() token.Pos            { return v.rec.pos }
func (v Value) IsPure() bool              { return v.rec.mem == ssa.NoValue }
func (v Value) IsMemory() bool            { return v.Valid() && v.Type().IsMemory() }
func (v Value) IsNoScan() bool            { return v.HasFlag(FlagNoScan) }
func (v Value) IsInBounds() bool          { return v.HasFlag(FlagInBounds) }
func (v Value) IsNonNil() bool            { return v.HasFlag(FlagNonNil) }
func (v Value) UsesDStack() bool          { return v.HasFlag(FlagDStack) }
func (v Value) SymName() string           { return v.fn.pkg.Symbol(v.rec.auxSym) }

func (v Value) String() string {
	if !v.Valid() {
		return "v?"
	}
	return v.rec.id.String()
}

// LongString formats v in cmd/compile/internal/ssa style:
// `v3 = Call <(int64,mem)> [pkg.Read] v1 v2`.
func (v Value) LongString() string {
	if !v.Valid() {
		return "<invalid value>"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s = %s <%s>", v.rec.id, v.rec.op, v.Type())
	switch v.rec.op {
	case OpParam, OpConstInt, OpSelectN, OpCoroAllocFrame, OpCoroSuspend:
		fmt.Fprintf(&sb, " [%d]", v.rec.auxInt)
	case OpCall, OpIfaceCall, OpGlobalAddr, OpFuncAddr, OpConstString:
		if v.fn.pkg.validSymID(v.rec.auxSym) {
			fmt.Fprintf(&sb, " [%s]", v.SymName())
		}
	}
	for i := range v.NumArgs() {
		fmt.Fprintf(&sb, " %s", v.ArgID(i))
	}
	if v.rec.mem != ssa.NoValue {
		fmt.Fprintf(&sb, " %s", v.rec.mem)
	}
	return sb.String()
}

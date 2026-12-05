package cl

import (
	"go/types"
	"strings"

	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

// The public Go wrappers decode selectors before calling a private shuffle.
// Propagate valid literal selectors without importing their switch statements.
func (p *context) foldSIMDShuffle(b llssa.Builder, fn *ssa.Function, args []ssa.Value) (llssa.Expr, bool) {
	name := fn.Name()
	singleGroup := 0
	switch name {
	case "ConcatPermuteScalars", "ConcatPermuteScalarsGrouped":
	case "PermuteScalars", "PermuteScalarsGrouped":
		singleGroup = 4
	case "PermuteScalarsHi", "PermuteScalarsHiGrouped", "PermuteScalarsLo", "PermuteScalarsLoGrouped":
		singleGroup = 8
	default:
		return llssa.Expr{}, false
	}
	obj, ok := fn.Object().(*types.Func)
	sig := fn.Signature
	if p.prog.Target().GOARCH != "amd64" || !ok || obj.Pkg() == nil || obj.Pkg().Path() != "simd/archsimd" ||
		sig.Recv() == nil || !types.Identical(obj.Type(), sig) || sig.Variadic() || sig.Results().Len() != 1 {
		return llssa.Expr{}, false
	}
	recv := sig.Recv().Type()
	shape, ok := llssa.SIMDNumericShape(recv)
	if !ok || !types.Identical(sig.Results().At(0).Type(), recv) {
		return llssa.Expr{}, false
	}
	group := int(128 * shape.Len() / simdVectorBits(recv))
	if strings.HasSuffix(name, "Grouped") != (int(shape.Len()) > group) {
		return llssa.Expr{}, false
	}
	count, limit := 4, 4
	values := args[1:]
	if singleGroup == 0 {
		count, limit = group, 2*group
		if (group != 2 && group != 4) || len(values) != count+1 || !types.Identical(values[count].Type(), recv) {
			return llssa.Expr{}, false
		}
		values = values[:count]
	} else if group != singleGroup || shape.Elem().(*types.Basic).Info()&types.IsInteger == 0 {
		return llssa.Expr{}, false
	}
	if len(values) != count {
		return llssa.Expr{}, false
	}
	var selectors [4]int
	for i, v := range values {
		s, ok := constInt(v)
		if !ok || !types.Identical(v.Type(), types.Typ[types.Uint8]) || s < 0 || s >= limit {
			return llssa.Expr{}, false
		}
		selectors[i] = s
	}
	x := p.compileValue(b, args[0])
	if singleGroup == 0 {
		return b.SIMDConcatPermuteScalars(x, p.compileValue(b, args[count+1]), selectors[:count]), true
	}
	// The standard one-input wrappers pack the four two-bit indices into
	// the immediate of their corresponding private operation.
	imm := uint64(selectors[0] | selectors[1]<<2 | selectors[2]<<4 | selectors[3]<<6)
	op := simdOperations[simdKey{"numeric", "p" + name[1:]}].op
	return b.SIMD(op, x.Type, x, p.prog.IntVal(imm, p.type_(types.Typ[types.Uint8], llssa.GoDecl))), true
}

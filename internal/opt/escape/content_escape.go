package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func unwindUintptrArithBase(fn goir.Func, id ssa.ValueID) ssa.ValueID {
	for depth := 0; depth < 8 && id != ssa.NoValue; depth++ {
		v := fn.Value(id)
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 0 {
				return ssa.NoValue
			}
			if v.Arg(0).Type().HasAnyPointer() {
				return v.ArgID(0)
			}
			id = v.ArgID(0)
		case goir.OpAdd, goir.OpSub:
			if v.NumArgs() < 2 {
				return ssa.NoValue
			}
			if b := unwindUintptrArithBase(fn, v.ArgID(0)); b != ssa.NoValue {
				return b
			}
			return unwindUintptrArithBase(fn, v.ArgID(1))
		default:
			return ssa.NoValue
		}
	}
	return ssa.NoValue
}

// applyContentEscapeArgs handles call arguments whose own container address
// does not escape (`!ParamEscapes`) but whose dereferenced contents may escape
// (`ParamContentEscapes`). Every value stored into any local container root
// reachable from arg (via resolveStoreRoots or aliasFrom provenance) is marked
// escaping while the container itself remains eligible for stack allocation.
func applyContentEscapeArgs(
	fn goir.Func,
	contentEscArgs []ssa.ValueID,
	storedIntoRoot map[ssa.ValueID][]ssa.ValueID,
	aliasFrom [][]ssa.ValueID,
	escapes []bool,
) {
	markRootContents := func(r ssa.ValueID) {
		for _, storedVal := range storedIntoRoot[r] {
			escapes[storedVal] = true
		}
		rv := fn.Value(r)
		if rv.Op() == goir.OpMakeIface || rv.Op() == goir.OpMakeClosure {
			for ai := range rv.NumArgs() {
				escapes[rv.ArgID(ai)] = true
			}
		}
	}

	visited := make([]int32, fn.NumValues())
	var visitGen int32
	queue := make([]ssa.ValueID, 0, 16)

	for _, arg := range contentEscArgs {
		argT := fn.Value(arg).Type()
		if !argT.Valid() || !argT.HasAnyPointer() {
			continue
		}
		if k := argT.Kind(); k == goir.TypeStruct || k == goir.TypeArray {
			escapes[arg] = true
			continue
		}
		roots, sinkEsc := resolveStoreRoots(fn, arg)
		for _, r := range roots {
			markRootContents(r)
		}
		visitGen++
		queue = queue[:0]
		visited[arg] = visitGen
		queue = append(queue, arg)
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			if cur != arg {
				markRootContents(cur)
			}
			for _, prev := range aliasFrom[cur] {
				if visited[prev] != visitGen {
					visited[prev] = visitGen
					queue = append(queue, prev)
				}
			}
		}
		if sinkEsc {
			escapes[arg] = true
		}
	}
}

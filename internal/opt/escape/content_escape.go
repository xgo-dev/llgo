package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// resolveStoreRoots finds root base value(s) behind an address derivation chain
// and reports whether storing through dst automatically escapes to caller/heap.
func resolveStoreRoots(fn goir.Func, dst ssa.ValueID) (roots []ssa.ValueID, sinkEscapes bool) {
	visited := make(map[ssa.ValueID]bool, 4)
	stack := []ssa.ValueID{dst}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == ssa.NoValue || visited[cur] {
			continue
		}
		visited[cur] = true
		cv := fn.Value(cur)
		switch cv.Op() {
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
			goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
			goir.OpIfaceData, goir.OpTypeAssert, goir.OpClosureEnv,
			goir.OpSliceAppend:
			if cv.NumArgs() > 0 {
				stack = append(stack, cv.ArgID(0))
			}
		case goir.OpSelectN:
			if cv.NumArgs() > 0 {
				src := cv.Arg(0)
				if isAllocSite(src) || src.Op() == goir.OpSliceSub || src.Op() == goir.OpSliceAppend ||
					(src.Op() == goir.OpIntrinsic && (src.SymName() == "unsafe.Slice" || src.SymName() == "unsafe.String")) {
					stack = append(stack, src.ID())
				} else {
					sinkEscapes = true
				}
			}
		case goir.OpIntrinsic:
			if (cv.SymName() == "unsafe.Slice" || cv.SymName() == "unsafe.String") && cv.NumArgs() > 0 {
				stack = append(stack, cv.ArgID(0))
			} else {
				sinkEscapes = true
			}
		case goir.OpPhi:
			for ai := range cv.NumArgs() {
				stack = append(stack, cv.ArgID(ai))
			}
		case goir.OpSliceMake:
			if cv.NumArgs() >= 2 {
				k := cv.Arg(0).Type().Kind()
				if k == goir.TypePointer || k == goir.TypeUnsafePtr {
					stack = append(stack, cv.ArgID(0))
					continue
				}
			}
			roots = append(roots, cur)
		case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMapMake,
			goir.OpMakeClosure, goir.OpMakeIface:
			roots = append(roots, cur)
		case goir.OpConvert:
			if isStringToBytes(cv) {
				roots = append(roots, cur)
			} else if cv.NumArgs() > 0 {
				a0 := cv.Arg(0)
				if a0.Type().Kind() == goir.TypeUintptr {
					// Follow safe pointer arithmetic `unsafe.Pointer(uintptr(p) + off)`
					// back to the base pointer p.
					if base := unwindUintptrArithBase(fn, a0.ID()); base != ssa.NoValue {
						stack = append(stack, base)
						continue
					}
					sinkEscapes = true
					continue
				}
				stack = append(stack, cv.ArgID(0))
			}
		default:
			// OpParam, OpGlobalAddr, OpLoad, OpCall result, etc.: storing into it escapes.
			sinkEscapes = true
		}
	}
	return roots, sinkEscapes
}

func unwindUintptrArithBase(fn goir.Func, id ssa.ValueID) ssa.ValueID {
	for depth := 0; depth < 8 && id != ssa.NoValue; depth++ {
		v := fn.Value(id)
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 0 {
				return ssa.NoValue
			}
			if v.Arg(0).Type().HasPointers() {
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
// (`ParamContentEscapes`). Every value stored into the argument's local
// container root(s) is marked escaping while the container itself remains
// eligible for stack allocation.
func applyContentEscapeArgs(
	fn goir.Func,
	contentEscArgs []ssa.ValueID,
	storedIntoRoot map[ssa.ValueID][]ssa.ValueID,
	escapes []bool,
) {
	for _, arg := range contentEscArgs {
		argT := fn.Value(arg).Type()
		if !argT.Valid() || !argT.HasPointers() {
			continue
		}
		if k := argT.Kind(); k == goir.TypeStruct || k == goir.TypeArray {
			escapes[arg] = true
			continue
		}
		roots, sinkEsc := resolveStoreRoots(fn, arg)
		if sinkEsc && len(roots) == 0 {
			escapes[arg] = true
			continue
		}
		for _, r := range roots {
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
		if sinkEsc {
			escapes[arg] = true
		}
	}
}

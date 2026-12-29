package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type loadSite struct {
	ptr       ssa.ValueID
	loadedVal ssa.ValueID
}

type loadLinkKey struct {
	root   ssa.ValueID
	loaded ssa.ValueID
}

func isDirectIfaceWordType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap,
		goir.TypeChan, goir.TypeFunc, goir.TypeInterface:
		return true
	}
	return false
}

// connectAliasedLoads connects every pointer-bearing load site (ptr -> loadedVal)
// to all values stored into any local root that ptr can alias along aliasFrom
// (including through OpTypeAssert, OpMakeIface, OpPhi, ParamAliasesReturn calls,
// and multi-level loads through local pointer containers) until a fixed point.
func connectAliasedLoads(
	nVals int,
	loadSites []loadSite,
	storedIntoRoot map[ssa.ValueID][]ssa.ValueID,
	aliasFrom [][]ssa.ValueID,
	addAlias func(src, dst ssa.ValueID),
) {
	if len(loadSites) == 0 || len(storedIntoRoot) == 0 {
		return
	}
	aliasUsed := make([]bool, nVals)
	for dst := range aliasFrom {
		for _, src := range aliasFrom[dst] {
			aliasUsed[src] = true
		}
	}
	for _, ls := range loadSites {
		aliasUsed[ls.ptr] = true
	}

	visited := make([]int32, nVals)
	var visitGen int32
	queue := make([]ssa.ValueID, 0, 16)
	linked := make(map[loadLinkKey]bool, len(loadSites)*2)

	for {
		needNext := false
		for _, ls := range loadSites {
			visitGen++
			queue = queue[:0]
			visited[ls.ptr] = visitGen
			queue = append(queue, ls.ptr)
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				if stored := storedIntoRoot[cur]; len(stored) > 0 {
					k := loadLinkKey{root: cur, loaded: ls.loadedVal}
					if !linked[k] {
						linked[k] = true
						for _, sv := range stored {
							addAlias(sv, ls.loadedVal)
							aliasUsed[sv] = true
						}
						if aliasUsed[ls.loadedVal] {
							needNext = true
						}
					}
				}
				for _, prev := range aliasFrom[cur] {
					if visited[prev] != visitGen {
						visited[prev] = visitGen
						queue = append(queue, prev)
					}
				}
			}
		}
		if !needNext {
			break
		}
	}
}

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
			goir.OpIfaceData, goir.OpTypeAssert:
			if cv.NumArgs() > 0 {
				stack = append(stack, cv.ArgID(0))
			} else {
				sinkEscapes = true
			}
		case goir.OpSelectN:
			if cv.NumArgs() > 0 {
				src := cv.Arg(0)
				if isAllocSite(src) || src.Op() == goir.OpSliceSub || src.Op() == goir.OpSliceAppend ||
					src.Op() == goir.OpTypeAssert ||
					(src.Op() == goir.OpConvert && !isStringToBytes(src)) ||
					(src.Op() == goir.OpIntrinsic && (src.SymName() == "unsafe.Slice" || src.SymName() == "unsafe.String")) {
					stack = append(stack, src.ID())
				} else if src.Op() == goir.OpMakeTuple {
					idx := int(cv.AuxInt())
					if idx >= 0 && idx < src.NumArgs() {
						stack = append(stack, src.ArgID(idx))
					} else {
						sinkEscapes = true
					}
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
		case goir.OpMakeIface:
			if cv.NumArgs() > 0 && isDirectIfaceWordType(cv.Arg(0).Type()) {
				stack = append(stack, cv.ArgID(0))
			} else {
				roots = append(roots, cur)
			}
		case goir.OpSliceAppend:
			roots = append(roots, cur)
			if cv.NumArgs() > 0 {
				bOp := cv.Arg(0).Op()
				if bOp != goir.OpConstNil && bOp != goir.OpConstZero {
					stack = append(stack, cv.ArgID(0))
				}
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
			goir.OpMakeClosure:
			roots = append(roots, cur)
		case goir.OpConvert:
			if isStringToBytes(cv) {
				roots = append(roots, cur)
			} else if cv.NumArgs() > 0 {
				a0 := cv.Arg(0)
				if a0.Type().Kind() == goir.TypeUintptr {
					if base := unwindUintptrArithBase(fn, a0.ID()); base != ssa.NoValue {
						stack = append(stack, base)
						continue
					}
					sinkEscapes = true
					continue
				}
				stack = append(stack, cv.ArgID(0))
			} else {
				sinkEscapes = true
			}
		default:
			// OpParam, OpGlobalAddr, OpClosureEnv, OpLoad, OpCall result, etc.:
			// storing through it conservatively escapes.
			sinkEscapes = true
		}
	}
	return roots, sinkEscapes
}

func propagateBackward(marked []bool, flowsFrom [][]ssa.ValueID) {
	queue := make([]ssa.ValueID, 0, 16)
	for i, m := range marked {
		if m {
			queue = append(queue, ssa.ValueID(i))
		}
	}
	for head := 0; head < len(queue); head++ {
		dst := queue[head]
		for _, src := range flowsFrom[dst] {
			if !marked[src] {
				marked[src] = true
				queue = append(queue, src)
			}
		}
	}
}

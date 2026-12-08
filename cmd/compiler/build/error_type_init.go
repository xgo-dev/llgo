package build

import (
	"github.com/xgo-dev/llgo/types"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/ssa"
)

func isErrorTypeGlobal(global *ssa.Global) bool {
	return global.Pkg.Pkg.Path() == "errors" && global.Name() == "errorType"
}

// The standard initializer obtains the canonical descriptor for error. Keep
// the variable and its initializer in the archive so linkname consumers and
// errors.As see the same descriptor at its original initialization point.
func optionalErrorTypeInitializer(init *ssa.Function) []cl.OptionalInitializer {
	if init == nil || init.Synthetic != "package initializer" {
		return nil
	}
	for _, block := range init.Blocks {
		var previous [3]int
		seen := 0
		for i, instr := range block.Instrs {
			if _, debug := instr.(*ssa.DebugRef); debug {
				continue
			}
			if store, ok := instr.(*ssa.Store); ok && seen >= len(previous) {
				if global, ok := store.Addr.(*ssa.Global); ok && global.Pkg == init.Pkg && isErrorTypeGlobal(global) {
					box, _ := block.Instrs[previous[0]].(*ssa.MakeInterface)
					typeOf, _ := block.Instrs[previous[1]].(*ssa.Call)
					elem, _ := block.Instrs[previous[2]].(*ssa.Call)
					start := previous[0]
					if isErrorTypeInitializerValue(store.Val, box, typeOf, elem) && cl.InitializerHasLocalUses(block.Instrs[start:i+1]) {
						return []cl.OptionalInitializer{{First: box, Store: store, Global: global}}
					}
				}
			}
			previous = [3]int{previous[1], previous[2], i}
			seen++
		}
	}
	return nil
}

func isErrorTypeInitializerValue(value ssa.Value, box *ssa.MakeInterface, typeOf, elem *ssa.Call) bool {
	if box == nil || typeOf == nil || elem == nil || value != elem ||
		elem.Call.Value != typeOf || elem.Call.Method == nil || elem.Call.Method.Name() != "Elem" ||
		len(elem.Call.Args) != 0 || len(typeOf.Call.Args) != 1 || typeOf.Call.Args[0] != box {
		return false
	}
	callee := typeOf.Call.StaticCallee()
	if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg.Path() != "internal/reflectlite" || callee.Name() != "TypeOf" {
		return false
	}
	arg, _ := box.X.(*ssa.Const)
	return arg != nil && arg.IsNil() && types.Identical(arg.Type(), types.NewPointer(types.Universe.Lookup("error").Type()))
}

package build

import (
	"github.com/xgo-dev/llgo/internal/env"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/ssa"
)

// SetFinalizer invokes the callback outside the SSA call graph. Include exact
// callback edges in the proof. An indirect registration or a callback whose
// target we cannot identify prevents link-time omission of initializers.
func initializerReachability(roots []*ssa.Function) *rta.Result {
	return initializerReachabilityWithGraph(roots, false)
}

func initializerReachabilityWithGraph(roots []*ssa.Function, wantGraph bool) *rta.Result {
	for _, root := range roots {
		if registersInitializerCallback(root) {
			return nil
		}
	}
	seen := make(map[*ssa.Function]bool)
	for {
		result := rta.Analyze(roots, wantGraph)
		hasRegistration := false
		for fn, info := range result.Reachable {
			if registersInitializerCallback(fn) {
				if info.AddrTaken {
					return nil
				}
				hasRegistration = true
			}
		}
		if !hasRegistration {
			return result
		}
		var callbacks []*ssa.Function
		for fn := range result.Reachable {
			if seen[fn] {
				continue
			}
			seen[fn] = true
			for _, block := range fn.Blocks {
				for _, instr := range block.Instrs {
					call, ok := instr.(ssa.CallInstruction)
					if !ok || !registersInitializerCallback(call.Common().StaticCallee()) {
						continue
					}
					common := call.Common()
					if len(common.Args) < 2 {
						return nil
					}
					target, known := initializerCallback(common.Args[1])
					if !known {
						return nil
					}
					if _, reachable := result.Reachable[target]; target != nil && !reachable {
						callbacks = append(callbacks, target)
					}
				}
			}
		}
		if len(callbacks) == 0 {
			return result
		}
		roots = append(roots[:len(roots):len(roots)], callbacks...)
	}
}

func registersInitializerCallback(fn *ssa.Function) bool {
	switch ssaFunctionPackagePath(fn) {
	case "runtime", env.LLGoRuntimePkg + "/internal/lib/runtime":
	default:
		return false
	}
	fn = initializerFunctionOrigin(fn)
	return fn.Name() == "SetFinalizer" || fn.Name() == "AddCleanup"
}

func initializerCallback(value ssa.Value) (*ssa.Function, bool) {
	for {
		switch v := value.(type) {
		case *ssa.MakeInterface:
			value = v.X
		case *ssa.ChangeInterface:
			value = v.X
		case *ssa.ChangeType:
			value = v.X
		case *ssa.Const:
			return nil, v.IsNil()
		case *ssa.Function:
			return v, len(v.Blocks) != 0
		case *ssa.MakeClosure:
			fn, ok := v.Fn.(*ssa.Function)
			return fn, ok && len(fn.Blocks) != 0
		default:
			return nil, false
		}
	}
}

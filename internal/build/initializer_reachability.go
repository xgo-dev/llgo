package build

import (
	"github.com/xgo-dev/llgo/internal/env"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/ssa"
)

// Finalizers and cleanups run outside the SSA call graph. Return their roots
// for callers checking paths in the graph. Unknown registrations prevent
// link-time omission of initializers.
func initializerReachability(roots []*ssa.Function, wantGraph bool) (*rta.Result, []*ssa.Function) {
	if len(roots) == 0 {
		return nil, nil
	}
	for _, root := range roots {
		if registersInitializerCallback(root) {
			return nil, nil
		}
	}
	roots = roots[:len(roots):len(roots)]
	var rootSet, seen map[*ssa.Function]bool
	for {
		result := rta.Analyze(roots, wantGraph)
		hasRegistration := false
		for fn, info := range result.Reachable {
			if registersInitializerCallback(fn) {
				if info.AddrTaken {
					return nil, nil
				}
				hasRegistration = true
			}
		}
		if !hasRegistration {
			return result, roots
		}
		if rootSet == nil {
			rootSet = make(map[*ssa.Function]bool, len(roots))
			for _, root := range roots {
				rootSet[root] = true
			}
			seen = make(map[*ssa.Function]bool)
		}
		var reanalyze bool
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
						return nil, nil
					}
					target, known := initializerCallback(common.Args[1])
					if !known {
						return nil, nil
					}
					if target == nil || rootSet[target] {
						continue
					}
					rootSet[target] = true
					roots = append(roots, target)
					if _, reachable := result.Reachable[target]; !reachable {
						reanalyze = true
					}
				}
			}
		}
		if !reanalyze {
			if result.CallGraph != nil {
				// A callback without call edges may have no graph node yet.
				for _, root := range roots {
					result.CallGraph.CreateNode(root)
				}
			}
			return result, roots
		}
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

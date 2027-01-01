package inline

import (
	"sync"

	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/target"
)

// DefaultHotMaxCost is the default PGO-boosted inline cost ceiling (4x default).
const DefaultHotMaxCost int32 = DefaultMaxCost * 4

var (
	boundPGOMu sync.RWMutex
	boundPGO   = make(map[*target.Spec]*pgo.Profile)
)

// BindPGO binds prof to a build-scoped *target.Spec pointer so downstream
// inline.Run invocations receiving that spec automatically apply PGO hot-edge
// budgets without mutating shared driver state. Callers MUST defer the returned
// unbind function.
func BindPGO(spec *target.Spec, prof *pgo.Profile) func() {
	if spec == nil || prof == nil {
		return func() {}
	}
	boundPGOMu.Lock()
	boundPGO[spec] = prof
	boundPGOMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			boundPGOMu.Lock()
			delete(boundPGO, spec)
			boundPGOMu.Unlock()
		})
	}
}

func lookupBoundPGO(spec *target.Spec) *pgo.Profile {
	if spec == nil {
		return nil
	}
	boundPGOMu.RLock()
	prof := boundPGO[spec]
	boundPGOMu.RUnlock()
	return prof
}

// PGOInlineCostLimit returns DefaultHotMaxCost when spec has a bound PGO
// profile with at least one hot callee in pkgPath, or 0 otherwise (preserving
// the canonical default inline ceiling).
func PGOInlineCostLimit(spec *target.Spec, pkgPath string) int32 {
	if prof := lookupBoundPGO(spec); prof != nil && prof.HasHotCalleeInPkg(pkgPath) {
		return DefaultHotMaxCost
	}
	return 0
}

// IsPGOHotFunc reports whether sym has hot CPU profile weight in the PGO
// profile bound to spec.
func IsPGOHotFunc(spec *target.Spec, sym string) bool {
	prof := lookupBoundPGO(spec)
	if prof == nil || sym == "" {
		return false
	}
	return prof.FuncSelfFraction(sym) >= pgo.DefaultHotEdgeThreshold ||
		prof.FuncCumFraction(sym) >= pgo.DefaultHotEdgeThreshold
}

func applyPGOBudget(
	prof *pgo.Profile,
	hotEdges map[string]uint64,
	callerSym string,
	callLine int64,
	calleeSym string,
	maxCost int32,
	hotMaxCost int32,
	curBudget int32,
) int32 {
	budget := curBudget
	if prof != nil {
		if b := prof.HotBudget(callerSym, callLine, calleeSym, maxCost, hotMaxCost); b > budget {
			budget = b
		}
	}
	if len(hotEdges) > 0 {
		if weight := hotEdges[callerSym+"->"+calleeSym]; weight > 0 {
			if hotMaxCost > budget {
				budget = hotMaxCost
			}
		}
	}
	return budget
}

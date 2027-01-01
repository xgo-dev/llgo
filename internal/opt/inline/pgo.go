package inline

import "github.com/xgo-dev/llgo/internal/pgo"

// DefaultHotMaxCost is the default PGO-boosted inline cost ceiling (4x default).
const DefaultHotMaxCost int32 = DefaultMaxCost * 4

// PGOInlineCostLimit returns DefaultHotMaxCost when prof has at least one hot
// callee in pkgPath, or 0 otherwise (preserving the canonical default inline
// ceiling).
func PGOInlineCostLimit(prof *pgo.Profile, pkgPath string) int32 {
	if prof != nil && prof.HasHotCalleeInPkg(pkgPath) {
		return DefaultHotMaxCost
	}
	return 0
}

// IsPGOHotFunc reports whether sym has hot CPU profile weight in prof.
func IsPGOHotFunc(prof *pgo.Profile, sym string) bool {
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

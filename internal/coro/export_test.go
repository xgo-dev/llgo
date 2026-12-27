package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// ComputeROIRawLiveSetsForTest exposes exact raw per-suspend-site ROI liveness
// (before pre-split compression and conditional rematerialization) for formal
// equivalence tests comparing buildPostSuspendLiveness against full-CFG
// ssa.BuildLiveness.
func ComputeROIRawLiveSetsForTest(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts) ([]SuspendSite, [][]ssa.ValueID) {
	dt := fn.DomTree()
	rpo := dt.RPO()
	reachable := make([]bool, fn.NumBlocks())
	for _, b := range rpo {
		reachable[b] = true
	}
	scan := scanFuncSuspendInfo(pkg, fn, rpo, facts)
	postBlocks := computePostSuspendBlocks(fn, scan.sites, reachable)
	isTracked := func(vid ssa.ValueID) bool {
		return isSpillTrackedValue(fn, vid, scan.uncondRemat)
	}
	lv := buildPostSuspendLiveness(fn, rpo, scan.sites, scan.sitesByBlock, postBlocks, isTracked)
	sites := make([]SuspendSite, len(scan.sites))
	liveLists := make([][]ssa.ValueID, len(scan.sites))
	for si := range scan.sites {
		s := &scan.sites[si]
		sites[si] = SuspendSite{
			StateID:   int32(si + 1),
			CallValue: s.callVal,
			Block:     s.block,
		}
		live := computeLiveAfterSite(fn, lv, s, isTracked)
		for u := live.Next(0); u >= 0; u = live.Next(u + 1) {
			liveLists[si] = append(liveLists[si], ssa.ValueID(u))
		}
	}
	return sites, liveLists
}

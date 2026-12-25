package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// hasAnyLandingPad performs a fast O(numBlocks) pre-DomTree scan to detect
// whether preFn contains any OpLandingPad or BlockInvoke.
func hasAnyLandingPad(preFn *lir.Func) bool {
	for bi := range preFn.NumBlocks() {
		b := preFn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke {
			return true
		}
		for vi := range b.NumValues() {
			op := b.Value(vi).Op
			if op == lir.OpPhi {
				continue
			}
			if op == lir.OpLandingPad {
				return true
			}
			break
		}
	}
	return false
}

// collectReachableLandingPads returns all reachable blocks in rpo whose first
// non-Phi instruction is OpLandingPad.
func collectReachableLandingPads(preFn *lir.Func, rpo []ssa.BlockID) []ssa.BlockID {
	var lpads []ssa.BlockID
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			op := b.Value(vi).Op
			if op == lir.OpPhi {
				continue
			}
			if op == lir.OpLandingPad {
				lpads = append(lpads, bid)
			}
			break
		}
	}
	return lpads
}

// lpadHasActiveShadowFrame reports whether the function's own shadow frame is
// already pushed on entry to landingpad block lpadBID. When true, the region
// push point (r.pushBlock or r.preheaderBlk) strictly dominates lpadBID so
// restoring *r.tlsVal = frameVal is sound; when false, the landingpad must
// restore the entry-saved caller shadowTop (*tlsVal = savedTopVal).
func lpadHasActiveShadowFrame(needShadow bool, sp *shadowPlan, lpadBID ssa.BlockID) bool {
	if !needShadow || sp.regionOf[lpadBID] == 0 {
		return false
	}
	r := &sp.regions[sp.regionOf[lpadBID]-1]
	return lpadBID != r.pushBlock || r.preheaderSrc != ssa.NoBlock
}

// selectSharedTLSBlock chooses the dominating shared runtime.tlsPtr() block
// (or ssa.NoBlock when regions emit region-local TLS loads or $resume reuses
// Param(0)) and marks regions eligible to share that TLS value.
func selectSharedTLSBlock(
	dt *ssa.DomTree,
	isResumeTLS bool,
	needSavedTop bool,
	needShadow bool,
	existingTLSBlocks []ssa.BlockID,
	sp *shadowPlan,
) ssa.BlockID {
	if isResumeTLS {
		for i := range sp.regions {
			sp.regions[i].useSharedTLS = true
		}
		return ssa.NoBlock
	}
	switch {
	case needSavedTop:
		for i := range sp.regions {
			sp.regions[i].useSharedTLS = true
		}
		return 0
	case len(existingTLSBlocks) > 0 && needShadow && len(sp.regions) == 1 && sp.regions[0].preheaderSrc == ssa.NoBlock:
		tlsBlocks := make([]ssa.BlockID, 0, len(existingTLSBlocks)+1)
		tlsBlocks = append(tlsBlocks, sp.regions[0].pushBlock)
		tlsBlocks = append(tlsBlocks, existingTLSBlocks...)
		sp.regions[0].useSharedTLS = true
		return domLCA(dt, tlsBlocks)
	case len(existingTLSBlocks) > 0:
		tlsBlock := domLCA(dt, existingTLSBlocks)
		for i := range sp.regions {
			r := &sp.regions[i]
			domTarget := r.pushBlock
			if r.preheaderSrc != ssa.NoBlock {
				domTarget = r.preheaderSrc
			}
			if dt.Dominates(tlsBlock, domTarget) {
				r.useSharedTLS = true
			}
		}
		return tlsBlock
	default:
		return ssa.NoBlock
	}
}

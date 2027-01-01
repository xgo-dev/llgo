package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type deferPushInfo struct {
	block      ssa.BlockID
	pos        int
	val        ssa.ValueID
	handleVal  ssa.ValueID // data handle produced by OpDeferPush, if any
	maySuspend bool
}

type funcSuspendScan struct {
	deferPushes       []deferPushInfo
	hasDeferRun       bool
	hasNonDStackAlloc bool
	uncondRemat       map[ssa.ValueID]bool
	sites             []siteInfo
	sitesByBlock      map[ssa.BlockID][]int
}

func scanFuncSuspendInfo(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
) funcSuspendScan {
	return scanFuncSuspendInfoWithLocal(pkg, fn, rpo, facts, nil)
}

// scanFuncSuspendInfoWithLocal merges defer-push collection, suspend-site
// discovery, unconditional-remat classification, and native-stack OpAlloc
// detection into one RPO pass over reachable instructions (ignoring suspend
// sites inside statically-dead constant branches such as `if boring.Enabled`).
func scanFuncSuspendInfoWithLocal(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
) funcSuspendScan {
	pkgPath := ""
	if pkg != nil {
		pkgPath = pkg.PkgPath()
	}
	constLive := goir.ConstReachableBlocks(fn)
	type siteCand struct {
		block      ssa.BlockID
		pos        int
		vid        ssa.ValueID
		isDeferRun bool
	}

	var deferPushes []deferPushInfo
	var pushByHandle map[ssa.ValueID]deferPushInfo
	var uncondRemat map[ssa.ValueID]bool
	var cands []siteCand
	hasSuspDefer := false
	hasDeferRun := false
	hasNonDStackAlloc := false

	for _, bid := range rpo {
		b := fn.Block(bid)
		blkLive := int(bid) < len(constLive) && constLive[bid]
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			op := v.Op()

			if isUncondRematOp(op) {
				if uncondRemat == nil {
					uncondRemat = make(map[ssa.ValueID]bool)
				}
				uncondRemat[vid] = true
				continue
			}

			switch op {
			case goir.OpAlloc:
				if !v.UsesDStack() {
					hasNonDStackAlloc = true
				}
			case goir.OpDeferPush:
				if !blkLive {
					continue
				}
				sym := v.SymName()
				maySusp := true
				if sym != "" {
					maySusp = lookupLocalOrFactMaySuspend(pkg, facts, localMaySusp, sym)
				}
				if maySusp {
					hasSuspDefer = true
				}
				var handle ssa.ValueID
				if v.Type().IsTuple() {
					handle, _ = goir.FindAdjacentTupleProjs(b, pos, vid)
				} else if !v.IsMemory() {
					handle = vid
				}
				dp := deferPushInfo{
					block:      bid,
					pos:        pos,
					val:        vid,
					handleVal:  handle,
					maySuspend: maySusp,
				}
				deferPushes = append(deferPushes, dp)
				if handle != ssa.NoValue {
					if pushByHandle == nil {
						pushByHandle = make(map[ssa.ValueID]deferPushInfo)
					}
					pushByHandle[handle] = dp
				}
			case goir.OpDeferRun:
				if !blkLive {
					continue
				}
				hasDeferRun = true
				cands = append(cands, siteCand{block: bid, pos: pos, vid: vid, isDeferRun: true})
			default:
				if blkLive && isNonDeferSuspendOp(pkg, pkgPath, fn, v, facts, localMaySusp) {
					cands = append(cands, siteCand{block: bid, pos: pos, vid: vid})
				}
			}
		}
	}

	var sites []siteInfo
	var sitesByBlock map[ssa.BlockID][]int
	for _, c := range cands {
		v := fn.Value(c.vid)
		if c.isDeferRun {
			susp := hasSuspDefer
			if v.NumArgs() > 0 && pushByHandle != nil {
				if dp, ok := pushByHandle[v.ArgID(0)]; ok {
					susp = dp.maySuspend
				}
			}
			if !susp {
				continue
			}
		}

		b := fn.Block(c.block)
		splitEnd := c.pos
		var resProjs []ssa.ValueID
		var resTypes []goir.TypeID
		if v.Type().IsTuple() {
			nRes := v.Type().NumTupleElems() - 1
			resProjs = make([]ssa.ValueID, nRes)
			resTypes = make([]goir.TypeID, nRes)
			for ri := range nRes {
				resTypes[ri] = v.Type().TupleElemID(ri)
			}
			for j := c.pos + 1; j < b.NumValues(); j++ {
				pvid := b.ValueID(j)
				pv := fn.Value(pvid)
				if pv.Op() == goir.OpSelectN && pv.ArgID(0) == c.vid {
					idx := int(pv.AuxInt())
					if idx >= 0 && idx < nRes && !pv.IsMemory() {
						resProjs[idx] = pvid
					}
					splitEnd = j
				} else if pv.Op() != goir.OpSelectN {
					break
				}
			}
		} else if !v.IsMemory() {
			resProjs = []ssa.ValueID{c.vid}
			resTypes = []goir.TypeID{v.TypeID()}
		}

		if sitesByBlock == nil {
			sitesByBlock = make(map[ssa.BlockID][]int)
		}
		si := len(sites)
		sites = append(sites, siteInfo{
			block:       c.block,
			callVal:     c.vid,
			callPos:     c.pos,
			splitEndPos: splitEnd,
			resultProjs: resProjs,
			resultTypes: resTypes,
		})
		sitesByBlock[c.block] = append(sitesByBlock[c.block], si)
	}

	return funcSuspendScan{
		deferPushes:       deferPushes,
		hasDeferRun:       hasDeferRun,
		uncondRemat:       uncondRemat,
		hasNonDStackAlloc: hasNonDStackAlloc,
		sites:             sites,
		sitesByBlock:      sitesByBlock,
	}
}

func isNonDeferSuspendOp(pkg *goir.Package, pkgPath string, fn goir.Func, v goir.Value, facts *ipa.ProgramFacts, localMaySusp map[string]bool) bool {
	return ipa.ValueMaySuspend(pkg, fn, v, facts, func(sym string) bool {
		return lookupLocalOrFactMaySuspend(pkg, facts, localMaySusp, sym)
	}, false)
}

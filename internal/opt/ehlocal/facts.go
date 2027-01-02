package ehlocal

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// verifyStaticInnerDefers computes all OpDeferPush sites (other than recIdx)
// reachable on any path from d_rec to (siteBlk, sitePos) without revisiting
// d_rec. Returns the ordered outer-to-inner dominance chain iff:
//  1. No OpDeferRun can execute along any path from d_rec to site.
//  2. Every intervening OpDeferPush is strictly dominated by d_rec, strictly
//     dominates site, forms a total dominance chain, and targets a proven
//     non-panicking, non-recovering, non-suspending, non-stack-inspecting func.
func (ac *analyzeCtx) verifyStaticInnerDefers(
	fn goir.Func,
	dt *ssa.DomTree,
	inRPO []bool,
	pushes []deferInfo,
	recIdx int,
	siteBlk ssa.BlockID,
	sitePos int,
) ([]int, bool) {
	rec := &pushes[recIdx]
	nBlks := fn.NumBlocks()

	onPath := make([]bool, nBlks)
	onPath[siteBlk] = true
	queue := []ssa.BlockID{siteBlk}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if cur == rec.blk {
			continue
		}
		cb := fn.Block(cur)
		for pi := range cb.NumPreds() {
			p := cb.Pred(pi)
			if inRPO[p] && !onPath[p] && dt.Dominates(rec.blk, p) {
				onPath[p] = true
				queue = append(queue, p)
			}
		}
	}

	for bi, ok := range onPath {
		if !ok {
			continue
		}
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			if b.Value(pos).Op() != goir.OpDeferRun {
				continue
			}
			if bid == rec.blk && pos <= rec.pos {
				continue
			}
			if bid == siteBlk && pos >= sitePos {
				continue
			}
			return nil, false
		}
	}

	var inner []int
	for i := range pushes {
		if i == recIdx {
			continue
		}
		d := &pushes[i]
		if !onPath[d.blk] {
			continue
		}
		if d.blk == rec.blk && d.pos <= rec.pos {
			continue
		}
		if d.blk == siteBlk && d.pos >= sitePos {
			continue
		}
		if !strictlyDominatesPos(dt, rec.blk, rec.pos, d.blk, d.pos) ||
			!strictlyDominatesPos(dt, d.blk, d.pos, siteBlk, sitePos) {
			return nil, false
		}
		if !ac.isInnerDeferSafe(fn, d) {
			return nil, false
		}
		inner = append(inner, i)
	}
	if len(inner) <= 1 {
		return inner, true
	}
	for i := 1; i < len(inner); i++ {
		for j := i; j > 0; j-- {
			a, b := &pushes[inner[j-1]], &pushes[inner[j]]
			if strictlyDominatesPos(dt, b.blk, b.pos, a.blk, a.pos) {
				inner[j-1], inner[j] = inner[j], inner[j-1]
			}
		}
	}
	for i := 0; i+1 < len(inner); i++ {
		a, b := &pushes[inner[i]], &pushes[inner[i+1]]
		if !strictlyDominatesPos(dt, a.blk, a.pos, b.blk, b.pos) {
			return nil, false
		}
	}
	return inner, true
}

func strictlyDominatesPos(dt *ssa.DomTree, b1 ssa.BlockID, pos1 int, b2 ssa.BlockID, pos2 int) bool {
	if b1 == b2 {
		return pos1 < pos2
	}
	return dt.Dominates(b1, b2)
}

func (ac *analyzeCtx) isInnerDeferSafe(fn goir.Func, d *deferInfo) bool {
	if d.sym == "" || !d.callee.Valid() || !d.callee.IsDefined() {
		return false
	}
	if d.callee.IsWrapper() || d.callee.HasFeature(goir.FeatHasDefer) || funcHasRecoverOp(d.callee) {
		return false
	}
	if ac.symMayPanic(d.sym) || ac.deferMaySuspend(d) {
		return false
	}
	if ac.funcInspectsStack(d.callee, make(map[string]bool), 0) {
		return false
	}
	if d.isClosure && !ac.canInlineInnerClosure(fn, d.callee) {
		return false
	}
	return true
}

func (ac *analyzeCtx) canInlineInnerClosure(caller, d goir.Func) bool {
	if d.Sym() == caller.Sym() || d.IsNoInline() || d.IsNoSplit() || d.HasUintptrEscapes() {
		return false
	}
	if d.IsNoWriteBarrier() != caller.IsNoWriteBarrier() {
		return false
	}
	if ac.opts.Race && !caller.IsNoRace() && d.IsNoRace() {
		return false
	}
	if d.HasFeature(goir.FeatHasDefer | goir.FeatHasCoroOp | goir.FeatHasInvalidOp) {
		return false
	}
	maxVals := maxInnerDeferValues
	if ac.opts.OptimizeSize {
		maxVals = maxSizeInnerValues
	}
	if d.NumValues() > maxVals || d.NumBlocks() > maxInnerDeferBlocks {
		return false
	}
	drpo := d.DomTree().RPO()
	if len(drpo) == 0 {
		return false
	}
	hasRet := false
	for _, bid := range drpo {
		b := d.Block(bid)
		if b.Kind() == goir.BlockExit {
			return false
		}
		if b.Kind() == goir.BlockRet {
			hasRet = true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == d.Sym() {
				return false
			}
		}
	}
	return hasRet
}

func (ac *analyzeCtx) canElideRecoverDefer(
	fn goir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	rec *deferInfo,
	siteByBlk map[ssa.BlockID]*panicSite,
	deferNoOp bool,
	deferRunBlks []ssa.BlockID,
) bool {
	if ac.facts != nil && ac.facts.HasPanicOnFault() {
		return false
	}
	if !deferNoOp {
		if len(deferRunBlks) > 1 && rec.callee.NumValues() > 24 {
			return false
		}
		for _, rb := range deferRunBlks {
			if !dt.Dominates(rec.blk, rb) {
				return false
			}
		}
	}

	truncReach := computeTruncatedReachable(fn, siteByBlk)
	reachAfterRec := reachableAfterPos(fn, truncReach, siteByBlk, rec.blk)
	for _, bid := range rpo {
		if !reachAfterRec[bid] {
			continue
		}
		b := fn.Block(bid)
		site := siteByBlk[bid]
		endPos := b.NumValues()
		if site != nil {
			endPos = site.pos
		}
		startPos := 0
		if bid == rec.blk {
			startPos = rec.pos + 1
		}
		for pos := startPos; pos < endPos; pos++ {
			v := b.Value(pos)
			if v.Op() == goir.OpDeferPush || v.Op() == goir.OpDeferRun {
				continue
			}
			if ac.valueMayUnwind(fn, v) {
				return false
			}
		}
		if site == nil && b.Kind() == goir.BlockExit {
			return false
		}
		if site != nil && site.kind == sitePanicHelper {
			hrpo := site.helper.DomTree().RPO()
			for _, hbid := range hrpo {
				hb := site.helper.Block(hbid)
				for hvi := range hb.NumValues() {
					hv := hb.Value(hvi)
					if hv.Op() == goir.OpPanic {
						continue
					}
					if ac.valueMayUnwind(site.helper, hv) {
						return false
					}
				}
			}
		}
	}
	return true
}

func (ac *analyzeCtx) valueMayUnwind(fn goir.Func, v goir.Value) bool {
	if goir.IsLocalPanicValue(v) {
		// Comma-ok OpTypeAssert (3-element tuple: (val, ok, mem)) never panics.
		if v.Op() == goir.OpTypeAssert && v.Type().IsTuple() && v.Type().NumTupleElems() == 3 {
			return false
		}
		return true
	}
	switch v.Op() {
	case goir.OpSliceMake, goir.OpChanMake, goir.OpChanSend, goir.OpChanRecv,
		goir.OpChanClose, goir.OpChanSelect, goir.OpGoSpawn,
		goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall:
		return true
	case goir.OpCall:
		return ac.symMayPanic(v.SymName())
	default:
		return false
	}
}

func (ac *analyzeCtx) symMayPanic(sym string) bool {
	if sym == "" {
		return true
	}
	if sym == "internal/abi.NoEscape" || sym == SymPanicNilError {
		return false
	}
	if rtcontract.HasAttr(sym, rtcontract.AttrNoPanic) {
		return false
	}
	if rtcontract.HasAttr(sym, rtcontract.AttrDirectPanic) {
		return true
	}
	if ac.facts != nil {
		if ac.facts.IsPrunedInitHelperCall(ac.pkg.PkgPath(), sym) {
			return false
		}
		if ac.opts.SpecFacts != nil {
			if ff, ok := ac.opts.SpecFacts[sym]; ok && ff.Reachable() {
				return ff.MayPanic()
			}
		}
		if ff := ac.facts.Func(sym); ff.Reachable() {
			return ff.MayPanic()
		}
		return true
	}
	callee := ac.pkg.Func(sym)
	if !callee.Valid() || !callee.IsDefined() {
		return true
	}
	return ac.localFuncMayPanic(callee, make(map[string]bool))
}

func (ac *analyzeCtx) localFuncMayPanic(fn goir.Func, visiting map[string]bool) bool {
	sym := fn.Sym()
	if res, ok := ac.localPanicMemo[sym]; ok {
		return res
	}
	if visiting[sym] {
		return true
	}
	visiting[sym] = true
	defer delete(visiting, sym)

	for _, bid := range fn.DomTree().RPO() {
		b := fn.Block(bid)
		if b.Kind() == goir.BlockExit {
			ac.localPanicMemo[sym] = true
			return true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall {
				if ac.symMayPanic(v.SymName()) {
					ac.localPanicMemo[sym] = true
					return true
				}
				continue
			}
			if ac.valueMayUnwind(fn, v) {
				ac.localPanicMemo[sym] = true
				return true
			}
		}
	}
	ac.localPanicMemo[sym] = false
	return false
}

func (ac *analyzeCtx) symMayRecover(sym string) bool {
	if sym == "" {
		return true
	}
	if ac.facts != nil {
		if ac.facts.IsPrunedInitHelperCall(ac.pkg.PkgPath(), sym) {
			return false
		}
		if ff := ac.facts.Func(sym); ff.Reachable() {
			return ff.MayRecover()
		}
	}
	if rtcontract.HasAttr(sym, rtcontract.AttrNoPanic) {
		return false
	}
	return true
}

func (ac *analyzeCtx) symMaySuspend(sym string) bool {
	if sym == "" {
		return true
	}
	if sym == "internal/abi.NoEscape" || sym == SymPanicNilError {
		return false
	}
	if ac.opts.SpecFacts != nil {
		if ff, ok := ac.opts.SpecFacts[sym]; ok {
			return ff.MaySuspend()
		}
	}
	if df, ok := ac.pkg.DerivedFuncFacts(sym); ok {
		return df.MaySuspend
	}
	if ac.facts != nil {
		if ac.facts.IsPrunedInitHelperCall(ac.pkg.PkgPath(), sym) {
			return false
		}
		return ac.facts.Func(sym).MaySuspend()
	}
	if rtcontract.HasAttr(sym, rtcontract.AttrNoSafepoint) || rtcontract.HasAttr(sym, rtcontract.AttrNoPanic) {
		return rtcontract.HasAttr(sym, rtcontract.AttrLeafSuspendInitiator) ||
			sym == "runtime.Goexit" || sym == "runtime.Gosched"
	}
	callee := ac.pkg.Func(sym)
	if !callee.Valid() || !callee.IsDefined() {
		return true
	}
	return ac.localFuncMaySuspend(callee, make(map[string]bool))
}

func (ac *analyzeCtx) localFuncMaySuspend(fn goir.Func, visiting map[string]bool) bool {
	sym := fn.Sym()
	if res, ok := ac.localSuspMemo[sym]; ok {
		return res
	}
	if visiting[sym] {
		return true
	}
	visiting[sym] = true
	defer delete(visiting, sym)

	for _, bid := range fn.DomTree().RPO() {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall {
				if ac.symMaySuspend(v.SymName()) {
					ac.localSuspMemo[sym] = true
					return true
				}
				continue
			}
			if ipa.ValueMaySuspend(ac.pkg, fn, v, nil, ac.symMaySuspend, false) {
				ac.localSuspMemo[sym] = true
				return true
			}
		}
	}
	ac.localSuspMemo[sym] = false
	return false
}

func (ac *analyzeCtx) deferMaySuspend(d *deferInfo) bool {
	if d.sym == "" {
		return true
	}
	return ac.symMaySuspend(d.sym)
}

func (ac *analyzeCtx) funcHasSuspendSite(fn goir.Func, rpo []ssa.BlockID) bool {
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			if ipa.ValueMaySuspend(ac.pkg, fn, b.Value(vi), ac.facts, ac.symMaySuspend, false) {
				return true
			}
		}
	}
	return false
}

func funcHasRecoverOp(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpRecover {
				return true
			}
		}
	}
	return false
}

func blockCanReachSelf(fn goir.Func, inRPO []bool, start ssa.BlockID) bool {
	n := fn.NumBlocks()
	seen := make([]bool, n)
	queue := make([]ssa.BlockID, 0, 8)
	sb := fn.Block(start)
	for si := range sb.NumSuccs() {
		s := sb.Succ(si)
		if s == start {
			return true
		}
		if int(s) < n && inRPO[s] && !seen[s] {
			seen[s] = true
			queue = append(queue, s)
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := fn.Block(queue[head])
		for si := range cur.NumSuccs() {
			s := cur.Succ(si)
			if s == start {
				return true
			}
			if int(s) < n && inRPO[s] && !seen[s] {
				seen[s] = true
				queue = append(queue, s)
			}
		}
	}
	return false
}

func computeTruncatedReachable(fn goir.Func, siteByBlk map[ssa.BlockID]*panicSite) []bool {
	n := fn.NumBlocks()
	reach := make([]bool, n)
	if n == 0 {
		return reach
	}
	reach[0] = true
	queue := []ssa.BlockID{0}
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		if s := siteByBlk[bid]; s != nil && s.kind == sitePanicHelper {
			continue
		}
		b := fn.Block(bid)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !reach[succ] {
				reach[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	return reach
}

func reachableAfterPos(fn goir.Func, truncReach []bool, siteByBlk map[ssa.BlockID]*panicSite, start ssa.BlockID) []bool {
	n := fn.NumBlocks()
	reach := make([]bool, n)
	if !truncReach[start] {
		return reach
	}
	reach[start] = true
	queue := []ssa.BlockID{start}
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		if s := siteByBlk[bid]; s != nil && s.kind == sitePanicHelper {
			continue
		}
		b := fn.Block(bid)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if truncReach[succ] && !reach[succ] {
				reach[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	return reach
}

func resultSlotAfterPos(fn goir.Func, pos int) bool {
	b0 := fn.Block(0)
	for ri := range fn.NumResultSlots() {
		sid := fn.ResultSlot(ri)
		if sid == ssa.NoValue {
			continue
		}
		for vi := pos; vi < b0.NumValues(); vi++ {
			if b0.ValueID(vi) == sid {
				return true
			}
		}
	}
	return false
}

func canDropSingleUseClosure(fn goir.Func, rpo []ssa.BlockID, cloID, cloValID, cloMemID, pushID ssa.ValueID) bool {
	if cloID == ssa.NoValue || cloValID == ssa.NoValue || cloMemID == ssa.NoValue {
		return false
	}
	useIdx := goir.BuildUseIndex(fn, rpo)
	if useIdx.UsedInCtrl[cloID] || useIdx.UsedInCtrl[cloValID] {
		return false
	}
	for _, uid := range useIdx.Users[cloID] {
		if uid != cloValID && uid != cloMemID {
			return false
		}
	}
	if len(useIdx.Users[cloValID]) != 1 || useIdx.Users[cloValID][0] != pushID {
		return false
	}
	return true
}

// isStaticallyNonNilIface reports whether an empty-interface value v is
// guaranteed to hold a non-nil dynamic type (e.g. OpMakeIface boxing any
// non-interface concrete type, even a typed nil pointer).
func isStaticallyNonNilIface(v goir.Value) bool {
	if !v.Valid() {
		return false
	}
	if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && v.AuxInt() == 0 && !v.IsMemory() {
		v = v.Arg(0)
	}
	if v.Op() == goir.OpMakeIface && v.NumArgs() >= 1 {
		srcT := v.Arg(0).Type()
		return srcT.Valid() && srcT.Kind() != goir.TypeInterface
	}
	return false
}

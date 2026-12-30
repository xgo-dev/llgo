package ehlocal

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	maxRecoverDeferValues = 200
	maxRecoverDeferBlocks = 32
	maxSizeDeferValues    = 80
	maxInnerDeferValues   = 60
	maxInnerDeferBlocks   = 12
	maxSizeInnerValues    = 24
	maxPanicHelperValues  = 28
	maxPanicHelperBlocks  = 4
	maxSizeHelperValues   = 14
	maxWalkDepth          = 12
)

type analyzeCtx struct {
	pkg             *goir.Package
	facts           *ipa.ProgramFacts
	opts            Options
	stackCheckMemo  map[string]bool
	localSuspMemo   map[string]bool
	localPanicMemo  map[string]bool
	panicHelperMemo map[string]bool
}

func newAnalyzeCtx(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) *analyzeCtx {
	return &analyzeCtx{
		pkg:             pkg,
		facts:           facts,
		opts:            opts,
		stackCheckMemo:  make(map[string]bool),
		localSuspMemo:   make(map[string]bool),
		localPanicMemo:  make(map[string]bool),
		panicHelperMemo: make(map[string]bool),
	}
}

func (ac *analyzeCtx) analyzeFunc(fn goir.Func) *funcPlan {
	if !fn.Valid() || !fn.IsDefined() || !fn.HasFeature(goir.FeatHasDefer) {
		return nil
	}
	if fn.IsWrapper() || fn.IsNoSplit() || fn.IsCoroResume() || fn.IsCoroResumeUnwind() {
		return nil
	}
	if fn.HasFeature(goir.FeatHasCoroOp | goir.FeatHasInvalidOp) {
		return nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil
	}
	nBlks := fn.NumBlocks()
	inRPO := make([]bool, nBlks)
	for _, bid := range rpo {
		inRPO[bid] = true
	}

	// 1. Collect reachable OpDeferPush and OpDeferRun in exact RPO order.
	var pushes []deferInfo
	pushByVal := make(map[ssa.ValueID]int)
	var deferRunBlks []ssa.BlockID
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpDeferPush:
				if v.Type().IsTuple() {
					return nil
				}
				sym := v.SymName()
				if strings.HasSuffix(sym, ".$deferChain") || strings.HasSuffix(sym, "$deferUnwind") {
					return nil
				}
				idx := len(pushes)
				if idx >= 64 {
					return nil
				}
				di := deferInfo{
					bit:    uint(idx),
					blk:    bid,
					pos:    pos,
					pushID: vid,
					sym:    sym,
				}
				ac.resolveDeferTarget(fn, v, &di)
				pushes = append(pushes, di)
				pushByVal[vid] = idx
			case goir.OpDeferRun:
				if v.Type().IsTuple() {
					return nil
				}
				deferRunBlks = append(deferRunBlks, bid)
			}
		}
	}
	if len(pushes) == 0 {
		return nil
	}

	// 2. Reject loop-resident defers (dynamic defer list).
	for i := range pushes {
		if blockCanReachSelf(fn, inRPO, pushes[i].blk) {
			return nil
		}
	}

	// 3. Require all deferred functions to be non-suspending; record whether
	// fn itself has suspend sites so OpDeferPush is never elided on a
	// suspending function (coro/defer lowers __llgo.eh.disarmDefer against
	// $deferState.mask0 while keeping $deferUnwind intact).
	for i := range pushes {
		if ac.deferMaySuspend(&pushes[i]) {
			return nil
		}
	}
	fnMaySuspend := ac.funcHasSuspendSite(fn, rpo)

	// 4. Locate the unique statically-known recovering defer d_rec.
	recIdx := -1
	for i := range pushes {
		d := &pushes[i]
		if !d.callee.Valid() {
			if ac.symMayRecover(d.sym) {
				return nil
			}
			continue
		}
		if funcHasRecoverOp(d.callee) {
			if recIdx >= 0 {
				return nil
			}
			recIdx = i
		} else if d.callee.HasFeature(goir.FeatHasDefer) {
			return nil
		}
	}
	if recIdx < 0 {
		return nil
	}
	rec := &pushes[recIdx]
	recAnyTID, singleRecID, ok := ac.validateRecoverDefer(fn, rec)
	if !ok {
		return nil
	}
	deferNoOp := deferIsNoOpOnNilRecover(rec.callee)
	canRetNonNil := deferCanReturnOnNonNilRecover(rec.callee)

	// 5. Find eligible local panic sites dominated by d_rec (only when D can
	// return without panicking when recover() != nil).
	var sites []panicSite
	siteByBlk := make(map[ssa.BlockID]*panicSite)
	if canRetNonNil {
		for _, bid := range rpo {
			if !dt.Dominates(rec.blk, bid) {
				continue
			}
			b := fn.Block(bid)
			if b.Kind() == goir.BlockExit && b.NumControls() == 1 {
				if pPos, pID, payID, found := findTailOpPanic(fn, b); found {
					if rec.blk == bid && pPos <= rec.pos {
						continue
					}
					if payT := fn.Value(payID).Type(); payT.Valid() && payT.Identical(ac.pkg.Type(recAnyTID)) {
						if chain, chainOK := ac.verifyStaticInnerDefers(fn, dt, inRPO, pushes, recIdx, bid, pPos); chainOK {
							sites = append(sites, panicSite{
								kind:       siteDirectPanic,
								blk:        bid,
								pos:        pPos,
								valID:      pID,
								payloadID:  payID,
								innerChain: chain,
							})
							continue
						}
					}
				}
			}
			for pos := range b.NumValues() {
				if rec.blk == bid && pos <= rec.pos {
					continue
				}
				v := b.Value(pos)
				if v.Op() != goir.OpCall {
					continue
				}
				helper := ac.pkg.Func(v.SymName())
				if !ac.isEligiblePanicHelper(fn, helper, recAnyTID) {
					continue
				}
				if bid == 0 && resultSlotAfterPos(fn, pos) {
					continue
				}
				chain, chainOK := ac.verifyStaticInnerDefers(fn, dt, inRPO, pushes, recIdx, bid, pos)
				if !chainOK {
					continue
				}
				sites = append(sites, panicSite{
					kind:       sitePanicHelper,
					blk:        bid,
					pos:        pos,
					valID:      v.ID(),
					helper:     helper,
					innerChain: chain,
				})
				break
			}
		}
		for i := range sites {
			siteByBlk[sites[i].blk] = &sites[i]
		}
	}

	// Ensure truncating at sitePanicHelper does not drop any surviving OpDeferPush.
	if len(sites) > 0 && len(pushes) > 1 {
		truncReach := computeTruncatedReachable(fn, siteByBlk)
		for i := range pushes {
			if !truncReach[pushes[i].blk] {
				return nil
			}
		}
	}

	// 6. Check whether d_rec can be elided completely and/or whether OpDeferRun
	// is a no-op on normal return.
	elideRecDefer := false
	elideDeferRun := false
	if len(pushes) == 1 {
		if deferNoOp {
			elideDeferRun = true
		}
		if !fnMaySuspend && len(sites) > 0 && ac.canElideRecoverDefer(fn, dt, rpo, rec, siteByBlk, deferNoOp, deferRunBlks) {
			elideRecDefer = true
		}
	}

	if len(sites) == 0 && (!elideDeferRun || len(deferRunBlks) == 0) {
		return nil
	}

	dropRecClo := false
	if elideRecDefer && rec.cloID != ssa.NoValue {
		dropRecClo = canDropSingleUseClosure(fn, rpo, rec.cloID, rec.cloValID, rec.cloMemID, rec.pushID)
	}

	// Only defers not strictly dominated by d_rec can remain armed after
	// innerChain and d_rec are disarmed on entry to the recovered return.
	hasOuterDefers := false
	for i := range pushes {
		if i == recIdx {
			continue
		}
		if !strictlyDominatesPos(dt, rec.blk, rec.pos, pushes[i].blk, pushes[i].pos) {
			hasOuterDefers = true
			break
		}
	}

	return &funcPlan{
		rpo:             rpo,
		pushes:          pushes,
		pushByVal:       pushByVal,
		recIdx:          recIdx,
		recAnyTID:       recAnyTID,
		singleRecoverID: singleRecID,
		deferNoOpOnNil:  deferNoOp,
		elideRecDefer:   elideRecDefer,
		elideDeferRun:   elideDeferRun,
		dropRecClo:      dropRecClo,
		hasOuterDefers:  hasOuterDefers,
		sites:           sites,
		siteByBlk:       siteByBlk,
	}
}

func (ac *analyzeCtx) resolveDeferTarget(fn goir.Func, pushV goir.Value, di *deferInfo) {
	sym := pushV.SymName()
	var cloID, cloValID, cloMemID ssa.ValueID
	var capArgs, directArgs []ssa.ValueID
	isClosure := false

	if sym == "" {
		if pushV.NumArgs() < 1 {
			return
		}
		var ok bool
		sym, cloID, cloValID, cloMemID, capArgs, ok = resolveStaticFuncVal(fn, pushV.ArgID(0))
		if !ok || sym == "" {
			return
		}
		isClosure = cloID != ssa.NoValue
		directArgs = collectArgIDs(pushV, 1)
	} else {
		callee := ac.pkg.Func(sym)
		if !callee.Valid() || !callee.IsDefined() {
			return
		}
		nParams := callee.Sig().NumParams()
		if pushV.NumArgs() == nParams+1 && pushV.Arg(0).Type().Kind() == goir.TypeFunc {
			cSym, cID, cvID, cmID, caps, ok := resolveStaticFuncVal(fn, pushV.ArgID(0))
			if !ok || cSym != sym {
				return
			}
			isClosure = cID != ssa.NoValue
			cloID, cloValID, cloMemID, capArgs = cID, cvID, cmID, caps
			directArgs = collectArgIDs(pushV, 1)
		} else if pushV.NumArgs() == nParams {
			directArgs = collectArgIDs(pushV, 0)
		} else {
			return
		}
	}

	callee := ac.pkg.Func(sym)
	if !callee.Valid() || !callee.IsDefined() {
		return
	}
	sig := callee.Sig()
	if !sig.Valid() || sig.IsNativeFunc() || sig.IsVariadic() || sig.NumParams() != len(directArgs) {
		return
	}
	for i, aid := range directArgs {
		if !sig.Param(i).Identical(fn.Value(aid).Type()) {
			return
		}
	}

	var capTypes []goir.Type
	if len(capArgs) > 0 {
		capTypes = make([]goir.Type, len(capArgs))
		for i, cid := range capArgs {
			capTypes[i] = fn.Value(cid).Type()
		}
	}
	envPlan, ok := analyzeCalleeClosureEnv(callee, capTypes)
	if !ok {
		return
	}

	var resTIDs []goir.TypeID
	if sig.NumResults() > 0 {
		resTIDs = make([]goir.TypeID, sig.NumResults())
		for ri := range sig.NumResults() {
			resTIDs[ri] = sig.ResultID(ri)
		}
	}

	di.sym = sym
	di.callee = callee
	di.isClosure = isClosure
	di.cloID = cloID
	di.cloValID = cloValID
	di.cloMemID = cloMemID
	di.capArgs = capArgs
	di.directArgs = directArgs
	di.envPlan = envPlan
	di.resTIDs = resTIDs
}

func collectArgIDs(v goir.Value, start int) []ssa.ValueID {
	n := v.NumArgs() - start
	if n <= 0 {
		return nil
	}
	out := make([]ssa.ValueID, n)
	for i := range n {
		out[i] = v.ArgID(start + i)
	}
	return out
}

func unwrapStaticFuncVal(fn goir.Func, id ssa.ValueID) goir.Value {
	for range 8 {
		v := fn.Value(id)
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == goir.TypeFunc && v.Arg(0).Type().Kind() == goir.TypeFunc &&
				v.Type().IsNativeFunc() == v.Arg(0).Type().IsNativeFunc() {
				id = v.ArgID(0)
				continue
			}
		case goir.OpPhi:
			if v.NumArgs() == 1 {
				id = v.ArgID(0)
				continue
			}
		}
		return v
	}
	return fn.Value(id)
}

func resolveStaticFuncVal(fn goir.Func, id ssa.ValueID) (sym string, cloID, cloValID, cloMemID ssa.ValueID, capArgs []ssa.ValueID, ok bool) {
	v := unwrapStaticFuncVal(fn, id)
	if v.Op() == goir.OpFuncAddr {
		if s := v.SymName(); s != "" {
			return s, ssa.NoValue, ssa.NoValue, ssa.NoValue, nil, true
		}
		return "", ssa.NoValue, ssa.NoValue, ssa.NoValue, nil, false
	}
	if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && v.AuxInt() == 0 {
		src := v.Arg(0)
		if src.Op() == goir.OpMakeClosure && src.SymName() != "" {
			_, memID := goir.FindTupleProjs(fn.Block(src.BlockID()), src.ID())
			caps := make([]ssa.ValueID, src.NumArgs())
			for i := range src.NumArgs() {
				caps[i] = src.ArgID(i)
			}
			return src.SymName(), src.ID(), v.ID(), memID, caps, true
		}
	}
	return "", ssa.NoValue, ssa.NoValue, ssa.NoValue, nil, false
}

func analyzeCalleeClosureEnv(callee goir.Func, capTypes []goir.Type) (*closureEnvPlan, bool) {
	rpo := callee.DomTree().RPO()
	var envIDs []ssa.ValueID
	for _, bid := range rpo {
		b := callee.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if callee.Value(vid).Op() == goir.OpClosureEnv {
				envIDs = append(envIDs, vid)
			}
		}
	}
	if len(envIDs) == 0 {
		return nil, true
	}
	if len(capTypes) == 0 {
		return nil, false
	}
	useIdx := goir.BuildUseIndex(callee, rpo)
	plan := &closureEnvPlan{
		skipVals: make(map[ssa.ValueID]bool, len(envIDs)*(1+len(capTypes))),
		loadCap:  make(map[ssa.ValueID]int, len(envIDs)*len(capTypes)),
	}
	for _, envID := range envIDs {
		if useIdx.UsedInCtrl[envID] {
			return nil, false
		}
		envT := callee.Value(envID).Type()
		if !envT.Valid() || envT.Kind() != goir.TypePointer || envT.Elem().Kind() != goir.TypeStruct {
			return nil, false
		}
		st := envT.Elem()
		if st.NumFields() != len(capTypes) {
			return nil, false
		}
		for fi := range st.NumFields() {
			if !st.FieldType(fi).Identical(capTypes[fi]) {
				return nil, false
			}
		}
		plan.skipVals[envID] = true
		for _, faID := range useIdx.Users[envID] {
			if useIdx.UsedInCtrl[faID] {
				return nil, false
			}
			fa := callee.Value(faID)
			if fa.Op() != goir.OpFieldAddr || fa.NumArgs() != 1 || fa.ArgID(0) != envID {
				return nil, false
			}
			fIdx := int(fa.AuxInt())
			if fIdx < 0 || fIdx >= len(capTypes) {
				return nil, false
			}
			plan.skipVals[faID] = true
			for _, ldID := range useIdx.Users[faID] {
				ld := callee.Value(ldID)
				if ld.Op() != goir.OpLoad || ld.NumArgs() != 1 || ld.ArgID(0) != faID || ld.Type().IsTuple() {
					return nil, false
				}
				if !ld.Type().Identical(capTypes[fIdx]) {
					return nil, false
				}
				plan.loadCap[ldID] = fIdx
			}
		}
	}
	return plan, true
}

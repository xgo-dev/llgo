package preempt

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	symRuntimeNoSuspendEnter = "runtime.rtNoSuspendEnter"
	symRuntimeNoSuspendExit  = "runtime.rtNoSuspendExit"
	noSuspendSuffix          = "$nosuspend"
)

func isMutexLockCall(sym string) bool {
	return sym == "(*internal/sync.Mutex).lockSlow" ||
		sym == "(*sync.Mutex).Lock" ||
		sym == "(*internal/sync.Mutex).Lock" ||
		sym == "(*sync.RWMutex).RLock" ||
		sym == "(*sync.RWMutex).Lock" ||
		sym == "sync.runtime_SemacquireRWMutexR" ||
		sym == "sync.runtime_SemacquireRWMutex"
}

func isMutexLockNeedsNilCheck(sym string) bool {
	return sym == "(*sync.Mutex).Lock" ||
		sym == "(*internal/sync.Mutex).Lock" ||
		sym == "(*sync.RWMutex).RLock" ||
		sym == "(*sync.RWMutex).Lock"
}

func isSyncLockPrimitiveMethod(sym string) bool {
	return hasPrefixStr(sym, "(*sync.Mutex).") ||
		hasPrefixStr(sym, "(*internal/sync.Mutex).") ||
		hasPrefixStr(sym, "(*sync.RWMutex).") ||
		hasPrefixStr(sym, "(*sync.rlocker).") ||
		hasPrefixStr(sym, "sync.runtime_Semacquire") ||
		hasPrefixStr(sym, "internal/sync.runtime_Semacquire")
}

func hasPrefixStr(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

func resolveStaticFuncArg(v goir.Value) (sym string, isNil bool) {
	for v.Valid() {
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == goir.TypeFunc && v.Arg(0).Type().Kind() == goir.TypeFunc {
				v = v.Arg(0)
				continue
			}
		case goir.OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && v.Arg(0).Op() == goir.OpMakeClosure {
				v = v.Arg(0)
				continue
			}
		case goir.OpFuncAddr, goir.OpMakeClosure:
			return v.SymName(), false
		case goir.OpConstNil, goir.OpConstZero:
			return "", true
		}
		return "", false
	}
	return "", false
}

func funcMaySuspendForRewrite(pkg *goir.Package, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts, sym string) bool {
	if specFacts != nil {
		if ff, ok := specFacts[sym]; ok {
			return ff.MaySuspend()
		}
	}
	if df, ok := pkg.DerivedFuncFacts(sym); ok {
		return df.MaySuspend
	}
	return facts.Func(sym).MaySuspend()
}

func callArgsNonSuspending(
	pkg *goir.Package,
	v goir.Value,
	mask uint64,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) bool {
	if mask == 0 {
		return false
	}
	for k := 0; mask != 0 && k < 64; k++ {
		bit := uint64(1) << uint(k)
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		if k >= v.NumArgs() {
			return false
		}
		argSym, isNil := resolveStaticFuncArg(v.Arg(k))
		if isNil {
			continue
		}
		if argSym == "" || funcMaySuspendForRewrite(pkg, facts, specFacts, argSym) {
			return false
		}
	}
	return true
}

func ensureRuntimeNoSuspendHooks(work *goir.Package) (enterSym, exitSym goir.SymID) {
	voidSig := work.AddFuncType(nil, nil, 0, false)
	for _, sym := range []string{symRuntimeNoSuspendEnter, symRuntimeNoSuspendExit} {
		if !work.Func(sym).Valid() {
			fb := work.NewFuncBuilder(sym, voidSig)
			fb.SetPolicy(goir.PolicyNoSplit)
			work.AddFunc(fb)
		}
	}
	return work.InternSymbol(symRuntimeNoSuspendEnter), work.InternSymbol(symRuntimeNoSuspendExit)
}

func ensureNoSuspendCalleeSym(work *goir.Package, origSym string) goir.SymID {
	nsSym := origSym + noSuspendSuffix
	if !work.Func(nsSym).Valid() {
		if orig := work.Func(origSym); orig.Valid() {
			fb := work.NewFuncBuilder(nsSym, orig.SigID())
			if orig.IsLinkOnce() {
				fb.SetPolicy(goir.PolicyLinkOnce)
			}
			work.AddFunc(fb)
		}
	}
	return work.InternSymbol(nsSym)
}

func derivedNoSuspendFacts(fn goir.Func, ff ipa.FuncFacts) goir.DerivedFuncFacts {
	df := goir.DerivedFuncFacts{
		MaySuspend:   false,
		MaySafepoint: ff.MaySafepoint(),
		IsPureLeaf:   false,
	}
	if es := ff.Escape(); es.Known() {
		df.HasEscape = true
		df.Escape = escapeSummaryToLocal(fn, es)
	}
	return df
}

// rewriteShortMutexNoSuspend performs two mechanical rewrites backed by
// whole-program IPA's structural short-mutex confirmation:
//  1. For every defined ShortMutexParamWrap function in work (e.g. sync.Once.Do,
//     sync.Once.doSlow, sync.OnceFunc, sync.OnceFunc$func1, user WithLock),
//     synthesizes sibling sym+"$nosuspend" wrapping ONLY Mutex.lockSlow/Lock
//     in runtime.rtNoSuspendEnter/Exit (never wrapping user callbacks, so
//     panic+recover cannot leak lockedCount).
//  2. Rewrites existing functions in work: wraps any Mutex.lockSlow/Lock inside
//     non-suspending functions (including inlined short-mutex leaves) with
//     rtNoSuspendEnter/Exit, and redirects calls to ShortMutexParamWrap callees
//     with statically non-suspending callback arguments to callee+"$nosuspend".
func rewriteShortMutexNoSuspend(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if facts == nil || work.PkgPath() == "runtime" || facts.IsSharedStdPkg(work.PkgPath()) || facts.ProgramCaps().PluginHostOpenWorld {
		return nil
	}
	pkgPath := work.PkgPath()
	allowPkgLockWrap := pkgPath != "internal/poll"
	origCount := work.NumFuncs()

	var enterSym, exitSym goir.SymID
	hooksReady := false
	getHooks := func() (goir.SymID, goir.SymID) {
		if !hooksReady {
			enterSym, exitSym = ensureRuntimeNoSuspendHooks(work)
			hooksReady = true
		}
		return enterSym, exitSym
	}

	// Pass A: Synthesize sym+"$nosuspend" for every defined ShortMutexParamWrap in work.
	for fi := range origCount {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		if !facts.HasFunc(sym) {
			continue
		}
		ff := facts.Func(sym)
		if !ff.ShortMutexParamWrap() {
			continue
		}
		nsSym := sym + noSuspendSuffix
		if existing := work.Func(nsSym); existing.Valid() && existing.IsDefined() {
			continue
		}
		isFactory := !ff.MaySuspend()
		if err := synthesizeNoSuspendClone(work, fn, nsSym, isFactory, facts, getHooks); err != nil {
			return fmt.Errorf("preempt: synthesize %s: %w", nsSym, err)
		}
		df := derivedNoSuspendFacts(fn, ff)
		work.SetDerivedFuncFacts(nsSym, df)
		if opts.SpecFacts != nil {
			opts.SpecFacts[nsSym] = ipa.FuncFactsFromDerived(df)
		}
	}

	// Pass B: Rewrite existing defined functions in work.
	for fi := range origCount {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		if facts.HasFunc(sym) && !facts.Func(sym).Reachable() {
			continue
		}
		fnNonSusp := !funcAllowsSuspendPoll(work, fn, facts, opts.SpecFacts)
		wrapLocks := allowPkgLockWrap && fnNonSusp && !isSyncLockPrimitiveMethod(sym)
		if !funcNeedsShortMutexRewrite(work, fn, wrapLocks, facts, opts.SpecFacts) {
			continue
		}
		if err := rewriteFuncShortMutex(work, fn, wrapLocks, facts, opts.SpecFacts, getHooks); err != nil {
			return fmt.Errorf("preempt: rewrite short-mutex %s: %w", sym, err)
		}
	}
	return nil
}

func funcNeedsShortMutexRewrite(
	work *goir.Package,
	fn goir.Func,
	wrapLocks bool,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpCall {
				continue
			}
			csym := v.SymName()
			if wrapLocks && isMutexLockCall(csym) {
				return true
			}
			if csym != "" && facts.HasFunc(csym) {
				cf := facts.Func(csym)
				if cf.ShortMutexParamWrap() && cf.ParamSuspendMask() != 0 &&
					callArgsNonSuspending(work, v, cf.ParamSuspendMask(), facts, specFacts) {
					return true
				}
			}
		}
	}
	return false
}

func synthesizeNoSuspendClone(
	work *goir.Package,
	fn goir.Func,
	nsSym string,
	isFactory bool,
	facts *ipa.ProgramFacts,
	getHooks func() (goir.SymID, goir.SymID),
) error {
	fb := work.NewFuncBuilder(nsSym, fn.SigID())
	pol := fn.Policy() &^ goir.PolicyExported
	if pol != 0 {
		fb.SetPolicy(pol)
	}
	fb.SetLoc(fn.Loc())
	fn.CopyInlSites(fb)

	rewriteOp := func(dstBlk goir.Block, v goir.Value, curMem ssa.ValueID, lookup func(ssa.ValueID) ssa.ValueID) (ssa.ValueID, ssa.ValueID, bool) {
		if isFactory && v.Op() == goir.OpMakeClosure {
			csym := v.SymName()
			if csym != "" && facts.HasFunc(csym) && facts.Func(csym).ShortMutexParamWrap() {
				nsTarget := ensureNoSuspendCalleeSym(work, csym)
				var args []ssa.ValueID
				if n := v.NumArgs(); n > 0 {
					args = make([]ssa.ValueID, n)
					for i := range n {
						args[i] = lookup(v.ArgID(i))
					}
				}
				memIn := ssa.NoValue
				if v.MemoryArg() != ssa.NoValue {
					memIn = curMem
				}
				nv := dstBlk.AddOp(goir.OpMakeClosure, v.TypeID(), memIn, v.AuxInt(), nsTarget, v.AuxType(), args...)
				copyValMeta(nv, v)
				nextMem := curMem
				if v.IsMemory() {
					nextMem = nv.ID()
				}
				return nv.ID(), nextMem, true
			}
			return ssa.NoValue, curMem, false
		}
		if v.Op() != goir.OpCall {
			return ssa.NoValue, curMem, false
		}
		csym := v.SymName()
		if !isFactory && csym != "" && facts.HasFunc(csym) && facts.Func(csym).ShortMutexParamWrap() {
			nsTarget := ensureNoSuspendCalleeSym(work, csym)
			var args []ssa.ValueID
			if n := v.NumArgs(); n > 0 {
				args = make([]ssa.ValueID, n)
				for i := range n {
					args[i] = lookup(v.ArgID(i))
				}
			}
			nv := dstBlk.AddOp(goir.OpCall, v.TypeID(), curMem, v.AuxInt(), nsTarget, v.AuxType(), args...)
			copyValMeta(nv, v)
			nextMem := curMem
			if v.IsMemory() {
				nextMem = nv.ID()
			}
			return nv.ID(), nextMem, true
		}
		if !isFactory && isMutexLockCall(csym) {
			return emitWrappedMutexLock(dstBlk, work, v, curMem, lookup, getHooks)
		}
		return ssa.NoValue, curMem, false
	}

	if err := cloneFuncWithRewrite(fb, fn, rewriteOp); err != nil {
		return err
	}
	if work.Func(nsSym).Valid() {
		work.ReplaceFunc(fb)
	} else {
		work.AddFunc(fb)
	}
	return nil
}

func rewriteFuncShortMutex(
	work *goir.Package,
	fn goir.Func,
	wrapLocks bool,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	getHooks func() (goir.SymID, goir.SymID),
) error {
	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fb.SetLoc(fn.Loc())
	fn.CopyInlSites(fb)

	rewriteOp := func(dstBlk goir.Block, v goir.Value, curMem ssa.ValueID, lookup func(ssa.ValueID) ssa.ValueID) (ssa.ValueID, ssa.ValueID, bool) {
		if v.Op() != goir.OpCall {
			return ssa.NoValue, curMem, false
		}
		csym := v.SymName()
		if wrapLocks && isMutexLockCall(csym) {
			return emitWrappedMutexLock(dstBlk, work, v, curMem, lookup, getHooks)
		}
		if csym != "" && facts.HasFunc(csym) {
			cf := facts.Func(csym)
			if cf.ShortMutexParamWrap() && cf.ParamSuspendMask() != 0 &&
				callArgsNonSuspending(work, v, cf.ParamSuspendMask(), facts, specFacts) {
				nsTarget := ensureNoSuspendCalleeSym(work, csym)
				var args []ssa.ValueID
				if n := v.NumArgs(); n > 0 {
					args = make([]ssa.ValueID, n)
					for i := range n {
						args[i] = lookup(v.ArgID(i))
					}
				}
				nv := dstBlk.AddOp(goir.OpCall, v.TypeID(), curMem, v.AuxInt(), nsTarget, v.AuxType(), args...)
				copyValMeta(nv, v)
				nextMem := curMem
				if v.IsMemory() {
					nextMem = nv.ID()
				}
				return nv.ID(), nextMem, true
			}
		}
		return ssa.NoValue, curMem, false
	}

	if err := cloneFuncWithRewrite(fb, fn, rewriteOp); err != nil {
		return err
	}
	work.ReplaceFunc(fb)
	return nil
}

func emitWrappedMutexLock(
	dstBlk goir.Block,
	work *goir.Package,
	v goir.Value,
	curMem ssa.ValueID,
	lookup func(ssa.ValueID) ssa.ValueID,
	getHooks func() (goir.SymID, goir.SymID),
) (ssa.ValueID, ssa.ValueID, bool) {
	enterSym, exitSym := getHooks()
	memTID := work.MemType()
	var args []ssa.ValueID
	if n := v.NumArgs(); n > 0 {
		args = make([]ssa.ValueID, n)
		for i := range n {
			args[i] = lookup(v.ArgID(i))
		}
	}
	m := curMem
	// Un-inlined Mutex/RWMutex lock methods may panic on a nil receiver;
	// nil-check BEFORE enter so a recovered nil-pointer panic can never leak
	// gp.lockedCount.
	if isMutexLockNeedsNilCheck(v.SymName()) && len(args) > 0 {
		nc := dstBlk.AddOp(goir.OpNilCheck, memTID, m, 0, 0, 0, args[0])
		if loc := v.Loc(); loc.IsValid() {
			nc.SetLoc(loc)
		}
		if site := v.InlSite(); site != 0 {
			nc.SetInlSite(site)
		}
		m = nc.ID()
	}
	enterCall := dstBlk.AddOp(goir.OpCall, memTID, m, 0, enterSym, 0)
	m = enterCall.ID()

	lockCall := dstBlk.AddOp(goir.OpCall, v.TypeID(), m, v.AuxInt(), v.AuxSym(), v.AuxType(), args...)
	copyValMeta(lockCall, v)
	m = lockCall.ID()

	exitCall := dstBlk.AddOp(goir.OpCall, memTID, m, 0, exitSym, 0)
	return exitCall.ID(), exitCall.ID(), true
}

func cloneFuncWithRewrite(
	fb *goir.FuncBuilder,
	fn goir.Func,
	rewrite func(dstBlk goir.Block, v goir.Value, curMem ssa.ValueID, lookup func(ssa.ValueID) ssa.ValueID) (ssa.ValueID, ssa.ValueID, bool),
) error {
	dt := fn.DomTree()
	rpo := dt.RPO()
	nOld := fn.NumBlocks()
	if len(rpo) == 0 {
		return nil
	}

	newBlk := make([]ssa.BlockID, nOld)
	for i := range nOld {
		newBlk[i] = ssa.NoBlock
	}
	for _, ob := range rpo {
		newBlk[ob] = fb.AddBlock()
	}

	valMap := make([]ssa.ValueID, fn.NumValues())
	visited := make([]bool, nOld)
	wiredOrigPreds := make([][]int, nOld)
	phisOf := make([][]clonedDataPhi, nOld)
	memOut := make([]ssa.ValueID, nOld)

	lookup := func(oldID ssa.ValueID) ssa.ValueID {
		if oldID == ssa.NoValue || int(oldID) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[oldID]
	}

	for _, ob := range rpo {
		origBlk := fn.Block(ob)
		nb := newBlk[ob]
		var curMem ssa.ValueID
		if ob == 0 {
			curMem = fb.InitMem()
			for vi := range origBlk.NumValues() {
				v := origBlk.Value(vi)
				switch v.Op() {
				case goir.OpInitMem:
					valMap[v.ID()] = curMem
				case goir.OpParam:
					pid := fb.Param(int(v.AuxInt()))
					copyValMeta(fb.Value(pid), v)
					valMap[v.ID()] = pid
				}
			}
		} else {
			curMem = memOut[dt.IDom(ob)]
			wp := wiredOrigPreds[ob]
			for vi := range origBlk.NumValues() {
				v := origBlk.Value(vi)
				if v.Op() != goir.OpPhi {
					continue
				}
				pArgs := make([]ssa.ValueID, len(wp))
				for k, origPredIdx := range wp {
					pArgs[k] = lookup(v.ArgID(origPredIdx))
				}
				newPhi := fb.AddPhi(nb, v.TypeID(), pArgs...)
				copyValMeta(fb.Value(newPhi), v)
				valMap[v.ID()] = newPhi
				phisOf[ob] = append(phisOf[ob], clonedDataPhi{origID: v.ID(), newID: newPhi})
				if v.IsMemory() {
					curMem = newPhi
				}
			}
		}

		dstBlk := fb.Block(nb)
		for vi := range origBlk.NumValues() {
			v := origBlk.Value(vi)
			switch v.Op() {
			case goir.OpInitMem, goir.OpParam, goir.OpPhi:
				continue
			}
			if newID, nextMem, ok := rewrite(dstBlk, v, curMem, lookup); ok {
				valMap[v.ID()] = newID
				curMem = nextMem
				continue
			}
			newID, nextMem := cloneInstruction(dstBlk, fb, v, curMem, lookup)
			valMap[v.ID()] = newID
			curMem = nextMem
		}

		memOut[ob] = curMem
		visited[ob] = true

		var spec goir.BlockSpec
		switch origBlk.Kind() {
		case goir.BlockPlain:
			spec = goir.Plain(newBlk[origBlk.Succ(0)])
		case goir.BlockIf:
			spec = goir.If(lookup(origBlk.Control(0)), newBlk[origBlk.Succ(0)], newBlk[origBlk.Succ(1)])
		case goir.BlockSwitch:
			cases := make([]goir.SwitchCase, origBlk.NumSwitchCases())
			for ci := range cases {
				cases[ci] = goir.SwitchCase{
					Value:  origBlk.SwitchCase(ci),
					Target: newBlk[origBlk.Succ(1+ci)],
				}
			}
			spec = goir.Switch(lookup(origBlk.Control(0)), newBlk[origBlk.Succ(0)], cases...)
		case goir.BlockRet:
			rets := make([]ssa.ValueID, origBlk.NumControls())
			for ci := range rets {
				rets[ci] = lookup(origBlk.Control(ci))
			}
			spec = goir.Ret(rets...)
		case goir.BlockExit:
			spec = goir.Exit(lookup(origBlk.Control(0)))
		case goir.BlockUnreachable:
			spec = goir.Unreachable()
		default:
			return fmt.Errorf("unsupported block kind %s in %s", origBlk.Kind(), ob)
		}

		for ei := range origBlk.NumSuccs() {
			se := origBlk.SuccEdge(ei)
			succOrig := se.Block()
			origPredIdx := se.Index()
			if !visited[succOrig] {
				wiredOrigPreds[succOrig] = append(wiredOrigPreds[succOrig], origPredIdx)
				continue
			}
			var phis []goir.PhiIncoming
			for _, dp := range phisOf[succOrig] {
				origPhi := fn.Value(dp.origID)
				phis = append(phis, goir.PhiIncoming{
					Phi:   dp.newID,
					Value: lookup(origPhi.ArgID(origPredIdx)),
				})
			}
			if len(phis) > 0 {
				spec = spec.WithEdgePhis(ei, phis...)
			}
		}

		fb.SetBlock(nb, spec)
		fb.SetBlockLoc(nb, origBlk.TermLoc(), origBlk.TermInlSite())
	}

	fn.RemapResultSlots(fb, lookup)
	fn.RemapVars(fb, lookup)
	return nil
}

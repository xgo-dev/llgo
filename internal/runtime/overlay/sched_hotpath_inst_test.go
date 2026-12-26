package overlay_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
)

func auditRTStepGAsm(fn *asmFunc) (preemptInsts, entryInsts int, errs []string) {
	if ws := fn.wholeStats(); ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("rtStepG whole function has %d memory barrier(s), want 0", ws.barriers))
	}

	sysmonBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "rtSysmonParked") {
			sysmonBlk = i
			break
		}
	}
	if sysmonBlk < 0 {
		errs = append(errs, "rtStepG missing rtSysmonParked check block")
		return 0, 0, errs
	}
	preBlk := -1
	for i := range fn.blocks {
		if slices.Contains(fn.blocks[i].succs, sysmonBlk) && fn.blockHasSym(i, "rtPreemptFlag") {
			preBlk = i
			break
		}
	}
	if preBlk < 0 {
		for i := range fn.blocks {
			if slices.Contains(fn.blocks[i].succs, sysmonBlk) {
				preBlk = i
				break
			}
		}
	}
	coldSkip := func(id int) bool {
		return !fn.blockHasAnyCall(id,
			"runtime.gcSTWPark", "runtime.rtInitMainThread",
			"runtime.rtPreemptOnStepStartWakeOrClear", "runtime.rtPreemptOnStepEndClear",
			"runtime.rtStepGRunInitial", "runtime.rtFinishG",
		)
	}
	if preBlk < 0 {
		errs = append(errs, "rtStepG missing predecessor block feeding rtSysmonParked")
	} else if pPath, ok := fn.shortestPath(preBlk, func(id int) bool {
		return id != preBlk && id != sysmonBlk && !fn.blockHasSym(id, "rtPreemptFlag")
	}, func(id int) bool {
		return id == preBlk || id == sysmonBlk || (coldSkip(id) && (fn.blockCalls(id, "runtime.rtStepGResume") || !fn.blockEndsWithRet(id)))
	}); !ok || len(pPath) < 2 {
		errs = append(errs, "rtStepG could not trace preempt fast path")
	} else {
		ps := fn.statsForPath(pPath[:len(pPath)-1], false)
		preemptInsts = ps.insts
		if ps.barriers != 0 || ps.anyAtoms != 0 || len(ps.directCalls) != 0 || ps.indirCalls != 0 {
			errs = append(errs, fmt.Sprintf("rtStepG preempt fast path has barriers=%d atomics=%d calls=%v indir=%d, want all 0",
				ps.barriers, ps.anyAtoms, ps.directCalls, ps.indirCalls))
		}
		if ps.insts > 24 {
			errs = append(errs, fmt.Sprintf("rtStepG preempt fast path = %d insts, budget <= 24", ps.insts))
		}
	}

	p1, ok1 := fn.shortestPath(0, func(id int) bool { return fn.blockHasSym(id, "gMainM") }, func(id int) bool {
		return coldSkip(id) && (fn.blockHasSym(id, "gMainM") || !fn.blockEndsWithRet(id))
	})
	p2, ok2 := fn.shortestPath(sysmonBlk, func(id int) bool { return fn.blockCalls(id, "runtime.rtStepGResume") }, func(id int) bool {
		return coldSkip(id) && (fn.blockCalls(id, "runtime.rtStepGResume") || !fn.blockEndsWithRet(id))
	})
	if ok1 && ok2 {
		mid, okMid := fn.shortestPath(p1[len(p1)-1], func(id int) bool { return id == sysmonBlk }, func(id int) bool {
			return coldSkip(id) && (id == sysmonBlk || !fn.blockEndsWithRet(id))
		})
		if okMid {
			full := append(append(append([]int(nil), p1...), mid[1:]...), p2[1:]...)
			var st instStats
			for idx, id := range full {
				for _, in := range fn.blocks[id].insts {
					if idx == len(full)-1 && in.isDirectCall && in.callee == "runtime.rtStepGResume" {
						break
					}
					st.addInst(in)
				}
			}
			entryInsts = st.insts
			if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
				errs = append(errs, fmt.Sprintf("rtStepG entry->resume fast path has barriers=%d atomics=%d calls=%v tails=%v, want all 0",
					st.barriers, st.anyAtoms, st.directCalls, st.tailCalls))
			}
			if st.insts > 100 {
				errs = append(errs, fmt.Sprintf("rtStepG entry->resume fast path = %d insts, budget <= 100", st.insts))
			}
		}
	} else {
		errs = append(errs, "rtStepG could not locate single-M entry->rtStepGResume path")
	}
	return preemptInsts, entryInsts, errs
}

func auditRTStepGResumeAsm(fn *asmFunc) (dispatchInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("rtStepGResume whole function has %d barrier(s), want 0", ws.barriers))
	}
	if ws.strongAtoms != 0 {
		errs = append(errs, fmt.Sprintf("rtStepGResume whole function has %d strong atomic(s), want 0", ws.strongAtoms))
	}
	indirBlk := -1
	for i := range fn.blocks {
		if fn.blockHasNonTLVIndirCall(i) {
			indirBlk = i
			break
		}
	}
	if indirBlk < 0 {
		errs = append(errs, "rtStepGResume missing indirect resume call/jump")
		return 0, errs
	}
	noCold := func(id int) bool {
		return !fn.blockHasAnyCall(id, "runtime.rtInitMainThread", "runtime.cframeIsOwnedSlow", "runtime.cframeIsInlineMultiM")
	}
	if ep, ok := fn.shortestPath(0, func(id int) bool { return id == indirBlk }, noCold); !ok {
		errs = append(errs, "rtStepGResume could not trace entry->indir path")
	} else {
		est := fn.statsForPath(ep, true)
		if est.barriers != 0 || est.anyAtoms != 0 || len(est.directCalls) != 0 || len(est.tailCalls) != 0 {
			errs = append(errs, fmt.Sprintf("rtStepGResume entry->indir has barriers=%d atomics=%d calls=%v tails=%v, want all 0",
				est.barriers, est.anyAtoms, est.directCalls, est.tailCalls))
		}
	}
	// Measure loop-header -> indirect coroutine dispatch fast path.
	startBlk := 0
	for i := 0; i <= indirBlk; i++ {
		if fn.blocks[i].isLoopHeader {
			startBlk = i
			break
		}
	}
	path, ok := fn.shortestPath(startBlk, func(id int) bool { return id == indirBlk }, noCold)
	if !ok {
		errs = append(errs, "rtStepGResume could not trace loop dispatch path to indirect resume call")
		return 0, errs
	}
	st := fn.statsForPath(path, true)
	dispatchInsts = st.insts
	if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 1 {
		errs = append(errs, fmt.Sprintf("rtStepGResume dispatch fast path has barriers=%d atomics=%d calls=%v tails=%v indir=%d",
			st.barriers, st.anyAtoms, st.directCalls, st.tailCalls, st.indirCalls))
	}
	if st.insts > 28 {
		errs = append(errs, fmt.Sprintf("rtStepGResume dispatch fast path = %d insts, budget <= 28", st.insts))
	}
	return dispatchInsts, errs
}

func auditGoreadyModeAsm(fn *asmFunc) (singleMInsts, handoffInsts int, errs []string) {
	singlePutBlk, multiPutBlk := -1, -1
	for i := range fn.blocks {
		if fn.blockCalls(i, "runtime.pRunqPut") {
			if fn.blockHasSym(i, "gMainM") {
				singlePutBlk = i
			} else {
				multiPutBlk = i
			}
		}
	}
	if singlePutBlk < 0 {
		errs = append(errs, "goreadyMode missing single-M gMainM->pRunqPut block")
	} else {
		allowSingle := func(id int) bool {
			return !fn.blockHasSym(id, "rtNeedWorkerMs") &&
				!fn.blockHasSym(id, "rtLockedMs") &&
				!fn.blockHasSym(id, "rtSysmonFutex") &&
				!fn.blockHasAnyCall(id, "runtime.rtWakeP", "runtime.rtWakeMainM", "runtime.globRunqPush", "runtime.rtInitMainThread")
		}
		p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == singlePutBlk }, func(id int) bool {
			return allowSingle(id) && (id == singlePutBlk || !fn.blockEndsWithRet(id))
		})
		p2, ok2 := fn.shortestPath(singlePutBlk, fn.blockEndsWithRet, allowSingle)
		if !ok1 || !ok2 {
			errs = append(errs, "goreadyMode could not trace single-M fast path through pRunqPut to ret")
		} else {
			full := append(append([]int(nil), p1...), p2[1:]...)
			st := fn.statsForPath(full, false)
			singleMInsts = st.insts
			if st.barriers != 0 || st.anyAtoms != 0 || st.osWakes != 0 {
				errs = append(errs, fmt.Sprintf("goreadyMode single-M fast path has barriers=%d atomics=%d osWakes=%d, want all 0",
					st.barriers, st.anyAtoms, st.osWakes))
			}
			for _, c := range append(st.directCalls, st.tailCalls...) {
				if c != "runtime.pRunqPut" {
					errs = append(errs, fmt.Sprintf("goreadyMode single-M fast path calls unexpected %s", c))
				}
			}
			if st.insts > 52 {
				errs = append(errs, fmt.Sprintf("goreadyMode single-M fast path = %d insts, budget <= 52", st.insts))
			}
		}
	}

	if multiPutBlk >= 0 {
		wdBlk := -1
		for i := range fn.blocks {
			if fn.blockHasSym(i, "rtWatchdogArmed") {
				wdBlk = i
				break
			}
		}
		if wdBlk < 0 {
			errs = append(errs, "goreadyMode missing rtWatchdogArmed direct-handoff block")
		} else {
			noWake := func(id int) bool {
				return !fn.blockHasAnyCall(id, "runtime.rtWakeP", "runtime.rtWakeMainM", "runtime.globRunqPush")
			}
			h1, ok1 := fn.shortestPath(multiPutBlk, func(id int) bool { return id == wdBlk }, func(id int) bool {
				return noWake(id) && (id == wdBlk || !fn.blockEndsWithRet(id))
			})
			h2, ok2 := fn.shortestPath(wdBlk, fn.blockEndsWithRet, noWake)
			if !ok1 || !ok2 {
				errs = append(errs, "goreadyMode multi-M direct-handoff path cannot return without rtWakeP")
			} else {
				full := append(append([]int(nil), h1...), h2[1:]...)
				st := fn.statsForPath(full, false)
				handoffInsts = st.insts
				if st.barriers != 0 || st.osWakes != 0 {
					errs = append(errs, fmt.Sprintf("goreadyMode direct-handoff fast path has barriers=%d osWakes=%d, want 0",
						st.barriers, st.osWakes))
				}
				for _, c := range append(st.directCalls, st.tailCalls...) {
					if c != "runtime.pRunqPut" {
						errs = append(errs, fmt.Sprintf("goreadyMode direct-handoff path calls unexpected %s", c))
					}
				}
				if st.insts > 28 {
					errs = append(errs, fmt.Sprintf("goreadyMode direct-handoff post-put = %d insts, budget <= 28", st.insts))
				}
			}
		}
	}
	return singleMInsts, handoffInsts, errs
}

func auditPRunqPutAsm(fn *asmFunc) (fastInsts int, errs []string) {
	if ws := fn.wholeStats(); ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("pRunqPut whole function has %d barrier(s), want 0", ws.barriers))
	}
	brBlk, singleRoot, ok := fn.findZeroBranchFromSym("rtMultiM")
	if !ok {
		errs = append(errs, "pRunqPut missing rtMultiM == 0 branch")
		return 0, errs
	}
	fastSub := fn.reachableSubgraph([]int{singleRoot}, func(id int) bool {
		return !fn.blockCalls(id, "runtime.pRunqPutSlow")
	})
	checkSet := append([]int{0}, fastSub...)
	if brBlk != 0 {
		checkSet = append(checkSet, brBlk)
	}
	st := fn.statsForPath(checkSet, false)
	if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("pRunqPut single-M fast subgraph has barriers=%d atomics=%d calls=%v tails=%v indir=%d, want all 0",
			st.barriers, st.anyAtoms, st.directCalls, st.tailCalls, st.indirCalls))
	}
	allSt := fn.statsForPath(fn.reachableSubgraph([]int{singleRoot}, nil), false)
	for _, c := range append(allSt.directCalls, allSt.tailCalls...) {
		if c != "runtime.pRunqPutSlow" {
			errs = append(errs, fmt.Sprintf("pRunqPut single-M branch calls forbidden %s (only pRunqPutSlow allowed)", c))
		}
	}
	if p, ok := fn.shortestPath(singleRoot, fn.blockEndsWithRet, func(id int) bool {
		return !fn.blockCalls(id, "runtime.pRunqPutSlow")
	}); !ok {
		errs = append(errs, "pRunqPut single-M path cannot reach ret without pRunqPutSlow")
	} else {
		prefix := len(fn.blocks[0].insts)
		if brBlk != 0 {
			prefix += len(fn.blocks[brBlk].insts)
		}
		fastInsts = prefix + fn.statsForPath(p, false).insts
		if fastInsts > 36 {
			errs = append(errs, fmt.Sprintf("pRunqPut single-M shortest path = %d insts, budget <= 36", fastInsts))
		}
	}
	return fastInsts, errs
}

func auditPRunqGetAsm(fn *asmFunc) (fastInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("pRunqGet whole function has %d barrier(s), want 0", ws.barriers))
	}
	if len(ws.directCalls) != 0 || len(ws.tailCalls) != 0 || ws.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("pRunqGet whole function must have 0 calls, got direct=%v tail=%v indir=%d",
			ws.directCalls, ws.tailCalls, ws.indirCalls))
	}
	brBlk, singleRoot, ok := fn.findZeroBranchFromSym("rtMultiM")
	if !ok {
		errs = append(errs, "pRunqGet missing rtMultiM == 0 branch")
		return 0, errs
	}
	checkSet := append([]int{0}, fn.reachableSubgraph([]int{singleRoot}, nil)...)
	if brBlk != 0 {
		checkSet = append(checkSet, brBlk)
	}
	st := fn.statsForPath(checkSet, false)
	if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
		errs = append(errs, fmt.Sprintf("pRunqGet single-M subgraph has barriers=%d atomics=%d calls=%v tails=%v, want all 0",
			st.barriers, st.anyAtoms, st.directCalls, st.tailCalls))
	}
	if p, ok := fn.shortestPath(singleRoot, fn.blockEndsWithRet, nil); !ok {
		errs = append(errs, "pRunqGet single-M path cannot reach ret")
	} else {
		fastInsts = len(fn.blocks[0].insts) + fn.statsForPath(p, false).insts
		if fastInsts > 24 {
			errs = append(errs, fmt.Sprintf("pRunqGet single-M fast hit = %d insts, budget <= 24", fastInsts))
		}
	}
	return fastInsts, errs
}

func auditRTWakePAsm(fn *asmFunc) (singleExitInsts, busyExitInsts, spinExitInsts int, errs []string) {
	ws := fn.wholeStats()
	for _, c := range append(ws.directCalls, ws.tailCalls...) {
		if c == "runtime.rtPopcount64" {
			errs = append(errs, "rtWakeP must not call runtime.rtPopcount64")
		}
	}
	if fn.hasCycleContaining(func(id int) bool {
		for _, in := range fn.blocks[id].insts {
			if in.isPopcount {
				return true
			}
		}
		return false
	}) {
		errs = append(errs, "rtWakeP must not contain a software popcount loop")
	}

	if _, singleRet, ok := fn.findZeroBranchFromSym("rtMultiM"); !ok {
		errs = append(errs, "rtWakeP missing rtMultiM == 0 fast exit")
	} else if p, okP := fn.shortestPath(singleRet, fn.blockEndsWithRet, nil); !okP {
		errs = append(errs, "rtWakeP single-M fast exit cannot reach ret")
	} else {
		st := fn.statsForPath(append([]int{0}, p...), false)
		singleExitInsts = st.insts
		if st.barriers != 0 || st.anyAtoms != 0 || st.osWakes != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
			errs = append(errs, fmt.Sprintf("rtWakeP single-M fast exit has barriers=%d atomics=%d osWakes=%d calls=%v tails=%v, want all 0",
				st.barriers, st.anyAtoms, st.osWakes, st.directCalls, st.tailCalls))
		}
		if st.insts > 20 {
			errs = append(errs, fmt.Sprintf("rtWakeP single-M fast exit = %d insts, budget <= 20", st.insts))
		}
	}

	maskBlk, spinBlk := -1, -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "rtRunningPMask") {
			maskBlk = i
		}
		if fn.blockHasSym(i, "rtSpinningMs") {
			spinBlk = i
		}
	}
	if maskBlk < 0 || spinBlk < 0 {
		errs = append(errs, fmt.Sprintf("rtWakeP missing rtRunningPMask (%d) or rtSpinningMs (%d) block", maskBlk, spinBlk))
		return singleExitInsts, 0, 0, errs
	}
	noSlow := func(id int) bool {
		return !fn.blockHasSym(id, "rtSysmonParked") && !fn.blockHasSym(id, "rtWorkerPark") &&
			!fn.blockHasAnyCall(id, "runtime.rtSpawnWorkerMIfAllowed", "runtime.rtWakeMainM", "runtime.rtSysmonWake")
	}
	if pBusy, ok := fn.shortestPath(maskBlk, fn.blockEndsWithRet, func(id int) bool { return id != spinBlk && noSlow(id) }); ok {
		st := fn.statsForPath(append([]int{0}, pBusy...), false)
		busyExitInsts = st.insts
		if st.barriers > 1 || st.popcountOps != 0 || st.osWakes != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
			errs = append(errs, fmt.Sprintf("rtWakeP all-Ps-busy fast exit has barriers=%d(<=1) popcnt=%d osWakes=%d calls=%v tails=%v",
				st.barriers, st.popcountOps, st.osWakes, st.directCalls, st.tailCalls))
		}
		if st.insts > 44 {
			errs = append(errs, fmt.Sprintf("rtWakeP all-Ps-busy fast exit = %d insts, budget <= 44", st.insts))
		}
	} else {
		errs = append(errs, "rtWakeP all-Ps-busy path cannot return without entering slow path")
	}
	if pSpin, ok := fn.shortestPath(spinBlk, fn.blockEndsWithRet, noSlow); ok {
		spinOnly := fn.statsForPath([]int{spinBlk}, false)
		if spinOnly.barriers != 0 || spinOnly.osWakes != 0 || len(spinOnly.directCalls) != 0 {
			errs = append(errs, fmt.Sprintf("rtWakeP rtSpinningMs block has barriers=%d osWakes=%d calls=%v, want 0",
				spinOnly.barriers, spinOnly.osWakes, spinOnly.directCalls))
		}
		st := fn.statsForPath(append([]int{0, maskBlk}, pSpin...), false)
		spinExitInsts = st.insts
		if st.barriers > 1 || st.popcountOps != 0 || st.osWakes != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
			errs = append(errs, fmt.Sprintf("rtWakeP spinning-M fast exit has barriers=%d(<=1) popcnt=%d osWakes=%d calls=%v tails=%v",
				st.barriers, st.popcountOps, st.osWakes, st.directCalls, st.tailCalls))
		}
		if st.insts > 48 {
			errs = append(errs, fmt.Sprintf("rtWakeP spinning-M fast exit = %d insts, budget <= 48", st.insts))
		}
	} else {
		errs = append(errs, "rtWakeP spinning-M path cannot return without entering slow path")
	}
	return singleExitInsts, busyExitInsts, spinExitInsts, errs
}

func auditRTFindRunnableFastAsm(fn *asmFunc) (fastInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 || ws.anyAtoms != 0 || ws.osWaits != 0 {
		errs = append(errs, fmt.Sprintf("rtFindRunnableFast whole function has barriers=%d atomics=%d osWaits=%d, want all 0",
			ws.barriers, ws.anyAtoms, ws.osWaits))
	}
	for _, c := range append(ws.directCalls, ws.tailCalls...) {
		if strings.Contains(c, "rtMutex") || strings.Contains(c, "lockSlow") || strings.Contains(c, "Futex") {
			errs = append(errs, fmt.Sprintf("rtFindRunnableFast calls forbidden %s", c))
		}
	}
	getBlk := -1
	for i := range fn.blocks {
		if fn.blockCalls(i, "runtime.pRunqGet") {
			getBlk = i
			break
		}
	}
	if getBlk < 0 {
		errs = append(errs, "rtFindRunnableFast missing runtime.pRunqGet fast path")
		return 0, errs
	}
	noGlob := func(id int) bool { return !fn.blockCalls(id, "runtime.globRunqPop") }
	p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == getBlk }, func(id int) bool {
		return noGlob(id) && (id == getBlk || !fn.blockEndsWithRet(id))
	})
	p2, ok2 := fn.shortestPath(getBlk, fn.blockEndsWithRet, noGlob)
	if !ok1 || !ok2 {
		errs = append(errs, "rtFindRunnableFast could not trace local pRunqGet fast hit to ret")
		return 0, errs
	}
	st := fn.statsForPath(append(append([]int(nil), p1...), p2[1:]...), false)
	fastInsts = st.insts
	if st.barriers != 0 || st.anyAtoms != 0 || st.osWaits != 0 {
		errs = append(errs, fmt.Sprintf("rtFindRunnableFast fast hit has barriers=%d atomics=%d osWaits=%d, want all 0",
			st.barriers, st.anyAtoms, st.osWaits))
	}
	for _, c := range append(st.directCalls, st.tailCalls...) {
		if c != "runtime.pRunqGet" {
			errs = append(errs, fmt.Sprintf("rtFindRunnableFast fast hit calls unexpected %s", c))
		}
	}
	if st.insts > 24 {
		errs = append(errs, fmt.Sprintf("rtFindRunnableFast fast hit = %d insts, budget <= 24", st.insts))
	}
	return fastInsts, errs
}

func auditGCAllocObjectAsm(fn *asmFunc) (tlabInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 || ws.anyAtoms != 0 || len(ws.directCalls) != 0 || ws.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("gcAllocObject whole function has barriers=%d atomics=%d directCalls=%v indir=%d, want all 0",
			ws.barriers, ws.anyAtoms, ws.directCalls, ws.indirCalls))
	}
	for i := range fn.blocks {
		if fn.blockHasSym(i, "gTLS") {
			errs = append(errs, "gcAllocObject must not reference gTLS directly")
		}
	}
	bumpBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "gcClassSizeTab") {
			bumpBlk = i
			break
		}
	}
	if bumpBlk < 0 {
		errs = append(errs, "gcAllocObject missing TLAB gcClassSizeTab bump block")
		return 0, errs
	}
	noSlow := func(id int) bool {
		return !fn.blockHasAnyCall(id, "runtime.gcAllocObjectSlow", "runtime.gcAllocObjectMultiM")
	}
	p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == bumpBlk }, func(id int) bool {
		return noSlow(id) && (id == bumpBlk || !fn.blockEndsWithRet(id))
	})
	p2, ok2 := fn.shortestPath(bumpBlk, fn.blockEndsWithRet, noSlow)
	if !ok1 || !ok2 {
		errs = append(errs, "gcAllocObject could not trace TLAB bump fast path to ret")
		return 0, errs
	}
	st := fn.statsForPath(append(append([]int(nil), p1...), p2[1:]...), false)
	tlabInsts = st.insts
	if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("gcAllocObject TLAB fast path has barriers=%d atomics=%d calls=%v tails=%v indir=%d, want all 0",
			st.barriers, st.anyAtoms, st.directCalls, st.tailCalls, st.indirCalls))
	}
	if st.insts > 40 {
		errs = append(errs, fmt.Sprintf("gcAllocObject TLAB fast path = %d insts, budget <= 40", st.insts))
	}
	return tlabInsts, errs
}

var reIRFuncFence = regexp.MustCompile(`\bfence\b`)

func auditSchedHotPathsLIRAndIR(t *testing.T, label string, cgu *lir.CGU, ir string, isPostOpt bool) {
	t.Helper()
	barrierFree := []string{
		"runtime.rtStepG", "runtime.rtStepGResume",
		"runtime.pRunqPut", "runtime.pRunqGet",
		"runtime.rtFindRunnableFast", "runtime.gcAllocObject",
	}
	for _, sym := range barrierFree {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("%s: missing LIR func %s", label, sym)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				if blk.Value(vi).Op == lir.OpFence {
					t.Errorf("%s: LIR %s must emit 0 OpFence instructions", label, sym)
				}
			}
		}
		body := extractAnyLLVMFuncBody(ir, sym)
		if body == "" {
			t.Fatalf("%s: missing LLVM IR body for %s", label, sym)
		}
		if reIRFuncFence.MatchString(body) {
			t.Errorf("%s: LLVM IR %s contains forbidden fence instruction", label, sym)
		}
	}
	if stepFn := cgu.Func("runtime.rtStepG"); stepFn != nil {
		relaxedStores := 0
		for bi := range stepFn.NumBlocks() {
			blk := stepFn.BlockAt(bi)
			for vi := range blk.NumValues() {
				if v := blk.Value(vi); v.Op == lir.OpAtomicStore && lir.AtomicOrdering(v.AuxInt) == lir.OrderMonotonic {
					relaxedStores++
				}
			}
		}
		if relaxedStores < 3 {
			t.Errorf("%s: LIR runtime.rtStepG has %d monotonic stores, want >= 3 (preemptRunSeq + preemptInStepG)", label, relaxedStores)
		}
	}
	if body := extractAnyLLVMFuncBody(ir, "runtime.gcAllocObject"); body != "" {
		for _, bad := range []string{"atomicrmw", "cmpxchg", "store atomic", "load atomic", "runtime.gTLS"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: LLVM IR runtime.gcAllocObject contains forbidden %q", label, bad)
			}
		}
	}
	if isPostOpt {
		if body := extractAnyLLVMFuncBody(ir, "runtime.rtWakeP"); body != "" && strings.Contains(body, "runtime.rtPopcount64") {
			t.Errorf("%s: post-opt LLVM IR runtime.rtWakeP must not call runtime.rtPopcount64", label)
		}
	}
}

// TestSchedHotPathInstructions locks down the -O2 LLVM IR and real clang -O2 -S
// machine instructions of LLGo's core scheduler and TLAB allocator hot paths on
// both darwin/arm64 (arm64-apple-macosx) and linux/amd64 (x86_64-unknown-linux-gnu).
func TestSchedHotPathInstructions(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	clangOK := be.ClangPath() != "" &&
		!strings.Contains(strings.ToLower(be.ClangVersion()), "apple clang") &&
		(be.ClangMajorVersion() == 0 || be.ClangMajorVersion() >= 21)

	targets := []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec := resolveSpec(t, tc.goos, tc.goarch)
			cgu := compileRuntimeOverlayCGU(t, spec)
			out, cerr := be.CompileCGU(cgu, backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(%s): %v", tc.triple, cerr)
			}
			auditSchedHotPathsLIRAndIR(t, tc.triple+"/pre-opt", cgu, out.IR, false)

			if !clangOK {
				t.Skipf("skipping -O2 asm audit for %s (clang=%q ver=%q; requires LLVM >= 21)",
					tc.triple, be.ClangPath(), be.ClangVersion())
			}

			optIR, optErr, err := runClangIR(be.ClangPath(), []string{
				"-x", "ir", "-O2", "-S", "-emit-llvm", "-target", tc.triple, "-Wno-override-module", "-o", "-", "-",
			}, out.IR)
			if err != nil {
				if strings.Contains(optErr, "unable to create target") || strings.Contains(optErr, "unknown target") {
					t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(optErr))
				}
				t.Fatalf("clang -O2 -emit-llvm (%s) failed: %v\n%s", tc.triple, err, optErr)
			}
			auditSchedHotPathsLIRAndIR(t, tc.triple+"/post-opt", cgu, optIR, true)

			asm, asmErr, err := runClangIR(be.ClangPath(), []string{
				"-x", "ir", "-O2", "-S", "-target", tc.triple, "-Wno-override-module", "-o", "-", "-",
			}, out.IR)
			if err != nil {
				if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
					t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(asmErr))
				}
				t.Fatalf("clang -O2 -S (%s) failed: %v\n%s", tc.triple, err, asmErr)
			}

			mustParse := func(sym string) *asmFunc {
				fn, perr := parseAsmFunc(asm, sym, tc.arch)
				if perr != nil {
					t.Fatalf("%s: %v", tc.triple, perr)
				}
				return fn
			}
			report := func(sym string, errs []string) {
				for _, e := range errs {
					t.Errorf("[%s] %s: %s", tc.triple, sym, e)
				}
			}

			preemptN, stepEntryN, errs := auditRTStepGAsm(mustParse("runtime.rtStepG"))
			report("runtime.rtStepG", errs)
			resumeN, errs := auditRTStepGResumeAsm(mustParse("runtime.rtStepGResume"))
			report("runtime.rtStepGResume", errs)
			goreadyP1N, goreadyHandoffN, errs := auditGoreadyModeAsm(mustParse("runtime.goreadyMode"))
			report("runtime.goreadyMode", errs)
			putN, errs := auditPRunqPutAsm(mustParse("runtime.pRunqPut"))
			report("runtime.pRunqPut", errs)
			getN, errs := auditPRunqGetAsm(mustParse("runtime.pRunqGet"))
			report("runtime.pRunqGet", errs)
			wakeP1N, wakeBusyN, wakeSpinN, errs := auditRTWakePAsm(mustParse("runtime.rtWakeP"))
			report("runtime.rtWakeP", errs)
			findN, errs := auditRTFindRunnableFastAsm(mustParse("runtime.rtFindRunnableFast"))
			report("runtime.rtFindRunnableFast", errs)
			allocN, errs := auditGCAllocObjectAsm(mustParse("runtime.gcAllocObject"))
			report("runtime.gcAllocObject", errs)

			t.Logf("[%s] fast-path inst counts: rtStepG(preempt=%d entry->resume=%d) rtStepGResume(loop->indir=%d) goreadyMode(P1=%d handoff=%d) pRunqPut(P1=%d) pRunqGet(P1=%d) rtWakeP(P1=%d busy=%d spin=%d) rtFindRunnableFast(hit=%d) gcAllocObject(tlab=%d)",
				tc.triple, preemptN, stepEntryN, resumeN, goreadyP1N, goreadyHandoffN, putN, getN, wakeP1N, wakeBusyN, wakeSpinN, findN, allocN)
		})
	}
}

// TestSchedHotPathInstAnalyzerMutants feeds synthetic arm64 and x86_64 assembly
// snippets into the exact same hot-path auditors and proves every injected
// barrier, atomic, popcount call, or futex wake regression is rejected.
func TestSchedHotPathInstAnalyzerMutants(t *testing.T) {
	check := func(name, sym string, arch asmArch, asm, wantReject string, run func(*asmFunc) []string) {
		t.Helper()
		fn, err := parseAsmFunc(asm, sym, arch)
		if err != nil {
			t.Fatalf("%s: parse failed: %v", name, err)
		}
		errs := run(fn)
		if wantReject == "" {
			if len(errs) != 0 {
				t.Fatalf("clean baseline %s unexpectedly failed: %v", name, errs)
			}
			return
		}
		if len(errs) == 0 {
			t.Fatalf("mutant %s was NOT rejected", name)
		}
		for _, e := range errs {
			if strings.Contains(e, wantReject) {
				return
			}
		}
		t.Fatalf("mutant %s rejected with %v, want substring %q", name, errs, wantReject)
	}

	stepAudit := func(fn *asmFunc) []string { _, _, e := auditRTStepGAsm(fn); return e }
	putAudit := func(fn *asmFunc) []string { _, e := auditPRunqPutAsm(fn); return e }
	getAudit := func(fn *asmFunc) []string { _, e := auditPRunqGetAsm(fn); return e }
	wakeAudit := func(fn *asmFunc) []string { _, _, _, e := auditRTWakePAsm(fn); return e }
	readyAudit := func(fn *asmFunc) []string { _, _, e := auditGoreadyModeAsm(fn); return e }
	allocAudit := func(fn *asmFunc) []string { _, e := auditGCAllocObjectAsm(fn); return e }

	// 1. rtStepG: dmb ish / stlr (arm64) and mfence / lock orl (x86_64).
	armStep := "_runtime.rtStepG:\n; %bb.0:\n\tadrp\tx8, _runtime.gMainM@PAGE\n\tldr\tw9, [x8, _runtime.rtPreemptFlag@PAGEOFF]\n\tcbz\tw9, LBB1_1\nLBB1_1:\n\tadrp\tx8, _runtime.rtSysmonParked@PAGE\n\tldr\tw8, [x8, _runtime.rtSysmonParked@PAGEOFF]\n\tcbz\tw8, LBB1_2\nLBB1_2:\n\tbl\t_runtime.rtStepGResume\n\tret\n; -- End function\n"
	check("arm64_step_clean", "runtime.rtStepG", asmArchARM64, armStep, "", stepAudit)
	check("arm64_step_dmb", "runtime.rtStepG", asmArchARM64, strings.Replace(armStep, "ldr\tw8", "dmb\tish\n\tldr\tw8", 1), "barrier", stepAudit)
	check("arm64_step_stlr", "runtime.rtStepG", asmArchARM64, strings.Replace(armStep, "ldr\tw8", "stlr\tw8, [x8]\n\tldr\tw8", 1), "atomic", stepAudit)

	amdStep := "runtime.rtStepG:\n# %bb.0:\n\tmovq\truntime.gMainM@GOTPCREL(%rip), %rax\n\tcmpl\t$0, runtime.rtPreemptFlag(%rip)\n\tje\t.LBB1_1\n.LBB1_1:\n\tmovl\truntime.rtSysmonParked(%rip), %eax\n\ttestl\t%eax, %eax\n\tje\t.LBB1_2\n.LBB1_2:\n\tcallq\truntime.rtStepGResume@PLT\n\tretq\n# -- End function\n"
	check("amd64_step_clean", "runtime.rtStepG", asmArchAMD64, amdStep, "", stepAudit)
	check("amd64_step_mfence", "runtime.rtStepG", asmArchAMD64, strings.Replace(amdStep, "movl\truntime.rtSysmonParked", "mfence\n\tmovl\truntime.rtSysmonParked", 1), "barrier", stepAudit)
	check("amd64_step_lock_orl", "runtime.rtStepG", asmArchAMD64, strings.Replace(amdStep, "movl\truntime.rtSysmonParked", "lock\torl\t$0, -64(%rsp)\n\tmovl\truntime.rtSysmonParked", 1), "barrier", stepAudit)

	// 2. Single-M pRunqPut & pRunqGet: stlr (arm64) and lock cmpxchg (x86_64).
	armPut := "_runtime.pRunqPut:\n; %bb.0:\n\tadrp\tx8, _runtime.rtMultiM@PAGE\n\tldr\tw8, [x8, _runtime.rtMultiM@PAGEOFF]\n\tcbz\tw8, LBB2_2\n; %bb.1:\n\tstlr\tw9, [x0]\n\tret\nLBB2_2:\n\tstr\tx1, [x0, #72]\n\tret\n; -- End function\n"
	check("arm64_put_clean", "runtime.pRunqPut", asmArchARM64, armPut, "", putAudit)
	check("arm64_put_stlr", "runtime.pRunqPut", asmArchARM64, strings.Replace(armPut, "str\tx1, [x0, #72]", "stlr\tx1, [x0]", 1), "atomic", putAudit)

	amdPut := "runtime.pRunqPut:\n# %bb.0:\n\tmovq\truntime.rtMultiM@GOTPCREL(%rip), %rax\n\tcmpl\t$0, (%rax)\n\tje\t.LBB2_2\n# %bb.1:\n\txchgq\t%rsi, 72(%rdi)\n\tretq\n.LBB2_2:\n\tmovq\t%rsi, 72(%rdi)\n\tretq\n# -- End function\n"
	check("amd64_put_clean", "runtime.pRunqPut", asmArchAMD64, amdPut, "", putAudit)
	check("amd64_put_lock", "runtime.pRunqPut", asmArchAMD64, strings.Replace(amdPut, "movq\t%rsi, 72(%rdi)", "lock\tcmpxchgq\t%rsi, 72(%rdi)", 1), "atomic", putAudit)

	armGet := "_runtime.pRunqGet:\n; %bb.0:\n\tadrp\tx8, _runtime.rtMultiM@PAGE\n\tldr\tw8, [x8, _runtime.rtMultiM@PAGEOFF]\n\tcbz\tw8, LBB2_2\n; %bb.1:\n\tcasal\tx1, xzr, [x0]\n\tret\nLBB2_2:\n\tldr\tx0, [x0, #72]\n\tret\n; -- End function\n"
	check("arm64_get_clean", "runtime.pRunqGet", asmArchARM64, armGet, "", getAudit)
	check("arm64_get_stlr", "runtime.pRunqGet", asmArchARM64, strings.Replace(armGet, "ldr\tx0, [x0, #72]", "stlr\txzr, [x0]\n\tldr\tx0, [x0, #72]", 1), "atomic", getAudit)

	// 3. rtWakeP: rtPopcount64 call & osFutexWake on fast exit.
	armWake := "_runtime.rtWakeP:\n; %bb.0:\n\tadrp\tx8, _runtime.rtMultiM@PAGE\n\tldr\tw8, [x8, _runtime.rtMultiM@PAGEOFF]\n\tcbz\tw8, LBB3_3\n; %bb.1:\n\tdmb\tish\n\tadrp\tx9, _runtime.rtRunningPMask@PAGE\n\tldapr\tx9, [x9]\n\tcmp\tx9, x8\n\tb.eq\tLBB3_3\n; %bb.2:\n\tadrp\tx8, _runtime.rtSpinningMs@PAGE\n\tldr\tw8, [x8, _runtime.rtSpinningMs@PAGEOFF]\n\tcbnz\tw8, LBB3_3\n; %bb.3:\n\tbl\t_runtime.rtSpawnWorkerMIfAllowed\nLBB3_3:\n\tret\n; -- End function\n"
	check("arm64_wake_clean", "runtime.rtWakeP", asmArchARM64, armWake, "", wakeAudit)
	check("arm64_wake_popcnt", "runtime.rtWakeP", asmArchARM64, strings.Replace(armWake, "bl\t_runtime.rtSpawnWorkerMIfAllowed", "bl\t_runtime.rtPopcount64\n\tbl\t_runtime.rtSpawnWorkerMIfAllowed", 1), "rtPopcount64", wakeAudit)
	check("arm64_wake_futex", "runtime.rtWakeP", asmArchARM64, strings.Replace(armWake, "cbnz\tw8, LBB3_3", "bl\t_runtime.osFutexWake\n\tcbnz\tw8, LBB3_3", 1), "osWakes=1", wakeAudit)

	amdWake := "runtime.rtWakeP:\n# %bb.0:\n\tmovq\truntime.rtMultiM@GOTPCREL(%rip), %rax\n\tcmpl\t$0, (%rax)\n\tje\t.LBB3_3\n# %bb.1:\n\tlock\torl\t$0, -64(%rsp)\n\tmovq\truntime.rtRunningPMask@GOTPCREL(%rip), %rax\n\tcmpq\t%rdx, (%rax)\n\tje\t.LBB3_3\n# %bb.2:\n\tmovq\truntime.rtSpinningMs@GOTPCREL(%rip), %rax\n\tcmpl\t$0, (%rax)\n\tjne\t.LBB3_3\n# %bb.3:\n\tcallq\truntime.rtSpawnWorkerMIfAllowed@PLT\n.LBB3_3:\n\tretq\n# -- End function\n"
	check("amd64_wake_clean", "runtime.rtWakeP", asmArchAMD64, amdWake, "", wakeAudit)
	check("amd64_wake_popcnt", "runtime.rtWakeP", asmArchAMD64, strings.Replace(amdWake, "callq\truntime.rtSpawnWorkerMIfAllowed@PLT", "callq\truntime.rtPopcount64@PLT\n\tcallq\truntime.rtSpawnWorkerMIfAllowed@PLT", 1), "rtPopcount64", wakeAudit)
	check("amd64_wake_futex", "runtime.rtWakeP", asmArchAMD64, strings.Replace(amdWake, "jne\t.LBB3_3", "callq\truntime.osFutexWake@PLT\n\tjne\t.LBB3_3", 1), "osWakes=1", wakeAudit)

	// 4. goreadyMode: osFutexWake & dmb ish on single-M fast path.
	armReady := "_runtime.goreadyMode:\n; %bb.0:\n\tadrp\tx8, _runtime.rtMultiM@PAGE\n\tldr\tw8, [x8, _runtime.rtMultiM@PAGEOFF]\n\tcbz\tw8, LBB4_1\n; %bb.1:\n\tret\nLBB4_1:\n\tadrp\tx8, _runtime.gMainM@PAGE+40\n\tldr\tx0, [x8, _runtime.gMainM@PAGEOFF+40]\n\tbl\t_runtime.pRunqPut\n\tret\n; -- End function\n"
	check("arm64_ready_clean", "runtime.goreadyMode", asmArchARM64, armReady, "", readyAudit)
	check("arm64_ready_wake", "runtime.goreadyMode", asmArchARM64, strings.Replace(armReady, "bl\t_runtime.pRunqPut", "bl\t_runtime.pRunqPut\n\tbl\t_runtime.osFutexWake", 1), "osWakes=1", readyAudit)
	check("arm64_ready_dmb", "runtime.goreadyMode", asmArchARM64, strings.Replace(armReady, "bl\t_runtime.pRunqPut", "dmb\tish\n\tbl\t_runtime.pRunqPut", 1), "barriers=1", readyAudit)

	amdReady := "runtime.goreadyMode:\n# %bb.0:\n\tmovq\truntime.rtMultiM@GOTPCREL(%rip), %rax\n\tcmpl\t$0, (%rax)\n\tje\t.LBB4_1\n# %bb.1:\n\tretq\n.LBB4_1:\n\tmovq\truntime.gMainM@GOTPCREL(%rip), %rdi\n\tcallq\truntime.pRunqPut@PLT\n\tretq\n# -- End function\n"
	check("amd64_ready_clean", "runtime.goreadyMode", asmArchAMD64, amdReady, "", readyAudit)
	check("amd64_ready_wake", "runtime.goreadyMode", asmArchAMD64, strings.Replace(amdReady, "callq\truntime.pRunqPut@PLT", "callq\truntime.pRunqPut@PLT\n\tcallq\truntime.osFutexWake@PLT", 1), "osWakes=1", readyAudit)

	// 5. gcAllocObject: injected atomic or call on TLAB bump fast path.
	armAlloc := "_runtime.gcAllocObject:\n; %bb.0:\n\tadrp\tx11, _runtime.gcClassSizeTab@PAGE\n\tadd\tx8, x10, x8\n\tstr\tx8, [x9]\n\tret\n; -- End function\n"
	check("arm64_alloc_clean", "runtime.gcAllocObject", asmArchARM64, armAlloc, "", allocAudit)
	check("arm64_alloc_stlr", "runtime.gcAllocObject", asmArchARM64, strings.Replace(armAlloc, "str\tx8, [x9]", "stlr\tx8, [x9]", 1), "atomic", allocAudit)
	check("arm64_alloc_call", "runtime.gcAllocObject", asmArchARM64, strings.Replace(armAlloc, "str\tx8, [x9]", "bl\t_runtime.tlsPtr\n\tstr\tx8, [x9]", 1), "directCalls=[runtime.tlsPtr]", allocAudit)
}

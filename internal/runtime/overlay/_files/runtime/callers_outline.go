//go:build llgo && !freestanding

package runtime

// Helper routines for deduplicating an outlined region helper's immediate
// parent physical frame in runtime.Callers and resumed coroutine stacks.

func rtConsumeOutlineParent(skipOutlineParent *string, name string) bool {
	if *skipOutlineParent == "" {
		return false
	}
	dup := name == *skipOutlineParent
	*skipOutlineParent = ""
	return dup
}

func rtAppendResumedGoroutineTailSkip(pc []uintptr, remSkip, written *int, skipOutlineParent string) {
	gp := rtCurrentG()
	if gp != nil && !gp.isCoro && rtGHasSavedAncestors(gp) {
		var small [rtStackSmallCap]uintptr
		pcs := rtCaptureSelfCoroAncestors(gp, &small)
		for i := 0; i < len(pcs); i++ {
			if skipOutlineParent != "" {
				q := pcs[i]
				if q > 1 {
					q--
				}
				if rtConsumeOutlineParent(&skipOutlineParent, rtPCLNSymName(q)) {
					continue
				}
			}
			if !rtAppendCallerPC(pc, remSkip, written, pcs[i], 0) {
				return
			}
		}
	}
	_ = rtAppendCallerPC(pc, remSkip, written, rtGoexitVirtPC()+1, 0)
}

func rtStopAtCoroOrSchedResumeSkip(fnAddr uintptr, flags uint32, pc []uintptr, remSkip, written *int, skipOutlineParent string) bool {
	if rtIsCoroBoundaryEntry(fnAddr, flags) {
		return true
	}
	if rtIsSchedResumeEntry(fnAddr) {
		rtAppendResumedGoroutineTailSkip(pc, remSkip, written, skipOutlineParent)
		return true
	}
	return false
}

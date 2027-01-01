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
	if gp != nil && !gp.isCoro && gp.rootFrame != nil && gp.activeFrame != nil && gp.rootFrame != gp.activeFrame {
		var small [rtStackSmallCap]uintptr
		n := rtCollectCoroChainPCs(gp.rootFrame, gp.activeFrame, &small[0], len(small))
		pcs := small[:n]
		if n == len(small) {
			big := make([]uintptr, rtMaxUnwindFrames)
			n = rtCollectCoroChainPCs(gp.rootFrame, gp.activeFrame, &big[0], len(big))
			pcs = big[:n]
		}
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

//go:build !llgo

package dsim

func rtDSimEnabled() bool { return false }

func rtDSimStart(seed uint64, gcEvery, preemptEvery uint32, maxSteps uint64) bool {
	_, _, _, _ = seed, gcEvery, preemptEvery, maxSteps
	return false
}

func rtDSimStop() {}

func rtDSimReadStats(out *[12]uint64) {
	if out != nil {
		*out = [12]uint64{}
	}
}

func rtDSimCheckNow(checkQuiescent bool) uint32 {
	_ = checkQuiescent
	return 0
}

func rtDSimTriggerOracleSelfTest(reasonCode uint32) uint32 {
	_ = reasonCode
	return 0
}

func rtIsSanitizerBuild() bool { return false }

func rtReadConcAndCFrame(concCycles, concMarked, cAllocs, cFrees *uint64) {
	*concCycles, *concMarked, *cAllocs, *cFrees = 0, 0, 0, 0
}

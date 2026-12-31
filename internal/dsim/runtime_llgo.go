//go:build llgo

package dsim

import _ "unsafe"

//go:linkname rtDSimEnabled runtime.rtDSimIsEnabled
func rtDSimEnabled() bool

//go:linkname rtDSimStart runtime.rtDSimStart
func rtDSimStart(seed uint64, gcEvery, preemptEvery uint32, maxSteps uint64) bool

//go:linkname rtDSimStop runtime.rtDSimStop
func rtDSimStop()

//go:linkname rtDSimReadStats runtime.rtDSimReadStats
func rtDSimReadStats(out *[12]uint64)

//go:linkname rtDSimCheckNow runtime.rtDSimCheckNow
func rtDSimCheckNow(checkQuiescent bool) uint32

//go:linkname rtDSimTriggerOracleSelfTest runtime.rtDSimTriggerOracleSelfTest
func rtDSimTriggerOracleSelfTest(reasonCode uint32) uint32

//go:linkname rtIsSanitizerBuild runtime.rtIsSanitizerBuild
func rtIsSanitizerBuild() bool

//go:linkname rtReadGCConcStats runtime.rtReadGCConcStats
func rtReadGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

//go:linkname rtCoroPoolStats runtime.coroPoolStats
func rtCoroPoolStats(outAllocs, outFrees, outReuses, outSlabs *uint64)

func rtReadConcAndCFrame(concCycles, concMarked, cAllocs, cFrees *uint64) {
	rtReadGCConcStats(concCycles, concMarked, nil, nil, nil, nil, nil)
	rtCoroPoolStats(cAllocs, cFrees, nil, nil)
}

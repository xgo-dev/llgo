//go:build llgo && baremetal && !esp32s31

package wifi

// No BT stack on this target: the counters have nothing to report and the
// scratch ladder has no blob to reclaim from.

func bluedroidTimerStats()   {}
func bluedroidPoolMark() uint32 { return 0 }
func bluedroidPoolReset(off uint32) {}
func bluedroidSramHistReset() {}

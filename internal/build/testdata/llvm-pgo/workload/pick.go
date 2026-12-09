package workload

import "sync/atomic"

var Hot, Cold atomic.Uint32

//go:noinline
func hitHot() { Hot.Add(1) }

//go:noinline
func hitCold() { Cold.Add(1) }

//go:noinline
func Pick(hot bool) {
	if hot {
		hitHot()
	} else {
		hitCold()
	}
}

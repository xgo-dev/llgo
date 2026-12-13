//go:build llgo && baremetal && !llgo.idf && esp32s31

package bluedroid

import "sync"

// Boot initializes the package state the llgo dead-global-init pass prunes:
// every Go-side writer of the package maps is reached only through C
// //export trampolines (the blob's callbacks), which the Go liveness
// analysis cannot see, so the package init gets dropped and the map vars
// stay nil. main must call Boot before any BT call.
//
// (The wifi session's report notes the pruning gate was only ever observed
// on a wasm-target build path, so the true cause was never proven; the
// defensive rebuild stays regardless - it is free.)

// Boot re-creates the pruned package variables.
func Boot() {
	taskSlots = map[uintptr]uintptr{}
	semDead = map[uintptr]bool{}
	mutexDead = map[uintptr]bool{}
	queueDead = map[uintptr]bool{}
	egDead = map[uintptr]bool{}
	timers = map[uintptr]*timerState{}
	timerSrv = make(chan struct{}, 1)
	evHisto = map[int32]int32{}
	blkIn = map[string]int{}
	blkOut = map[string]int{}
	semParked = map[uintptr]int{}
	semOwner = map[uintptr]uintptr{}
	queueBufPools = map[int]*sync.Pool{}
	bootInstall()
}

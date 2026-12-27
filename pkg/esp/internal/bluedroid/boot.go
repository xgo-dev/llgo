//go:build llgo && baremetal && esp32s31

package bluedroid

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
	// Radio windows corrupt the mark phase (see gcDefer), and the BT
	// heap outlasts any soak without collecting.
	gcDefer(true)
	// Every map is pre-sized here: a map that outgrows its buckets calls
	// GrowSliceAligned -> AllocU -> growHeap from inside the OSAL bridges,
	// and that growth path is the scan-window panic site. With the hints
	// below none of these maps ever re-bucket during BT operation (the
	// key sets are bounded: goroutine identities, library handles, the
	// fixed blocking-primitive tag strings).
	taskSlots = make(map[uintptr]uintptr, 128)
	semDead = make(map[uintptr]bool, 64)
	semFree = nil
	mutexDead = make(map[uintptr]bool, 64)
	mutexFree = nil
	queueDead = make(map[uintptr]bool, 64)
	egDead = make(map[uintptr]bool, 64)
	timers = make(map[uintptr]*timerState, 64)
	timerSrv = make(chan struct{}, 1)
	evHisto = make(map[int32]int32, 64)
	blkIn = make(map[string]int, 32)
	blkOut = make(map[string]int, 32)
	semParked = make(map[uintptr]int, 64)
	semOwner = make(map[uintptr]uintptr, 64)
	bootInstall()
}

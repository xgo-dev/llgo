//go:build llgo && baremetal && esp32s31

// The blob's host-side tasks ready fibers from the second hart, so every
// run-queue mutation is cross-core; the intrusive FIFO itself has no
// synchronization, so each push/pop takes the hardware spinlock
// (llgo_fiber_runq_lock in bluedroid_shared.c). Other targets run single-
// hart and get the no-op pair in fiber_runq_lock_other.go.
package runtime

import _ "unsafe"

//go:linkname runqLock C.llgo_fiber_runq_lock
func runqLock()

//go:linkname runqUnlock C.llgo_fiber_runq_unlock
func runqUnlock()

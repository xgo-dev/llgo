//go:build llgo && baremetal && !esp32s31

package runtime

// Single-hart targets have no cross-core run-queue mutation; the lock
// pair is a no-op (see fiber_runq_lock_esp32s31.go for the multi-hart
// binding).
func runqLock()   {}
func runqUnlock() {}

//go:build llgo && baremetal && esp32s3

package wakenet

// The esp32s3 runs the engine directly on core 0: the Xtensa LX7 has no
// PIE coprocessor, so the tie728 kernels execute in place and no cross-core
// job slot is needed.
func ensureCore() bool { return true }
func runCreate() bool  { cJobCreate(); return true }
func runDetect() bool  { cJobDetect(); return true }
func runDestroy() bool { cJobDestroy(); return true }

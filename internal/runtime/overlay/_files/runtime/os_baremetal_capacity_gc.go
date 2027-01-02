//go:build llgo && !(embedded && gc_nogc)

package runtime

// bmSetHeapCapacity records the bare-metal heap capacity for GC pacing.
//
//go:nosplit
func bmSetHeapCapacity(capacity uintptr) {
	gcHeapCapacity = capacity
}

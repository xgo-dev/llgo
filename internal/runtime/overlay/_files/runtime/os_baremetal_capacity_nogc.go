//go:build llgo && embedded && gc_nogc

package runtime

// bmSetHeapCapacity is a no-op when the runtime has no collector to pace.
//
//go:nosplit
func bmSetHeapCapacity(capacity uintptr) { _ = capacity }

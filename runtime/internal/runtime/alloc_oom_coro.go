//go:build coro

package runtime

// AllocU may be allocating a coroutine frame when the heap runs out.
// Report the failure without entering coroutine panic handling.
func allocOutOfMemory() {
	throw("out of memory")
}

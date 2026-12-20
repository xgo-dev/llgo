//go:build llgo && coro && !nogc && !baremetal && !wasm

package runtime

// A BDWGC callback can enqueue while allocating under a runtime lock.
// Sleep on its native condition without P or the scheduler lock.
func waitForCleanup() {
	cleanupQueue.mu.Unlock()
	enterNativeWait()
	cleanupQueue.mu.Lock()
	for cleanupQueue.head == nil {
		cleanupQueue.ready.Wait(&cleanupQueue.mu)
	}
	cleanupQueue.mu.Unlock()
	exitNativeWait()
	cleanupQueue.mu.Lock()
}

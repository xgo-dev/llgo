//go:build (!llgo || !coro) && !nogc && !baremetal && !wasm

package runtime

func waitForCleanup() { cleanupQueue.ready.Wait(&cleanupQueue.mu) }

//go:build llgo && coro && !baremetal && !wasm && (darwin || linux || windows)

package runtime

import psync "github.com/xgo-dev/llgo/runtime/internal/sync"

// Waiters of sync.Mutex and sync.Cond share the free list. Only registration
// takes the native lock; a contended G releases it before calling Park.
var waitQueuesLock psync.Mutex

func init() { waitQueuesLock.Init(nil) }

func syncNotifyStateCountForTesting() int {
	waitQueuesLock.Lock()
	n := 0
	notifyQueues.Range(func(_ uintptr, _ *semaWaitQueue) { n++ })
	waitQueuesLock.Unlock()
	return n
}

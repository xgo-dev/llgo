//go:build llgo && go1.25 && ((wasm && !(wasip1 && llgo.wasi_threads)) || (coro && !baremetal && !wasm && (darwin || linux || windows)))

package runtime

import _ "unsafe"

//go:linkname sync_runtime_SemacquireWaitGroup sync.runtime_SemacquireWaitGroup
func sync_runtime_SemacquireWaitGroup(addr *uint32, durable bool) {
	syncWaitGroupAcquire(addr, durable)
}

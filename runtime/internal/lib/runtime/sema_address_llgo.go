//go:build (windows || (linux && !baremetal) || (llgo && wasip1 && wasm && llgo.wasi_threads)) && (!llgo || !coro || wasm || baremetal)

package runtime

import (
	latomic "sync/atomic"

	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
)

func semaAcquire(addr *uint32) {
	for {
		value := latomic.LoadUint32(addr)
		if value != 0 && latomic.CompareAndSwapUint32(addr, value, value-1) {
			return
		}
		if handoffPOnWait {
			entersyscall()
		}
		psync.WaitUint32(addr, 0)
		if handoffPOnWait {
			exitsyscall()
		}
	}
}

func semaReleaseNative(addr *uint32) {
	latomic.AddUint32(addr, 1)
	psync.WakeUint32(addr)
}

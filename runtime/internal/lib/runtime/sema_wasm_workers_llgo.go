//go:build llgo && js && wasm && llgo.wasm.workers

package runtime

import (
	"unsafe"

	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
	"github.com/xgo-dev/llgo/runtime/internal/wasmsync"
)

var waitQueuesLock wasmSemaMutex

type wasmSemaMutex struct {
	mutex wasmsync.Mutex
}

func (m *wasmSemaMutex) Lock() {
	m.mutex.Lock(llruntime.CooperativeSafepoint)
}

func (m *wasmSemaMutex) Unlock() {
	m.mutex.Unlock()
}

//go:linkname sync_runtime_procPin sync.runtime_procPin
func sync_runtime_procPin() int {
	return llruntime.SchedulerProcID()
}

//go:linkname sync_runtime_procUnpin sync.runtime_procUnpin
func sync_runtime_procUnpin() {}

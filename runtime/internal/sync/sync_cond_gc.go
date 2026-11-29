//go:build !windows && !darwin && !wasm && !baremetal && !nogc && (!hybridgc || !linux || !(amd64 || arm64))

package sync

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
)

func condWait(cond *Cond, mutex *Mutex) c.Int {
	return bdwgc.CondWait(unsafe.Pointer(cond), unsafe.Pointer(mutex))
}

//go:build coro

package runtime

import "unsafe"

// PanicCoro records the panic on the current G so the caller can run its defers.
//
//llgo:coro Panic
func PanicCoro(v any) {
	if v == nil {
		v = &PanicNilError{}
	}
	capturePanicCallerFrames(v)
	if PanicPCSnapshot != nil {
		PanicPCSnapshot(v)
	}
	gp := getg()
	node := (*panicNode)(AllocRoot(unsafe.Sizeof(panicNode{})))
	node.prev = gp.panic_
	node.arg = v
	node.defer_ = gp.defer_
	gp.panic_ = unsafe.Pointer(node)
}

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
	gp.movePanicToDefer(node, gp.defer_)
}

// A panic in the last defer jumps from defer_unwind straight to rethrow,
// skipping defer_exit. Advance the panic and g.defer_ to link without longjmp.
//
//	outer: defer catch(); f() -> f: defer raise() -> Rethrow$coro(outer_defer)
//	g.defer_: f_defer -> outer_defer
//
//llgo:coro Rethrow
func RethrowCoro(link *Defer) {
	gp := getg()
	if ptr := gp.panic_; ptr != nil {
		if gp.panicIsSuspended(ptr) {
			return
		}
		gp.movePanicToDefer((*panicNode)(ptr), link)
	} else if gp.goexit {
		// TODO: coroutine Goexit unwinding.
	}
}

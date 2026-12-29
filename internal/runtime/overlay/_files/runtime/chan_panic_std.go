//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pre-boxed channel runtime errors raised via //go:nosplit ehRaisePanicVal so
// channel/select paths remain recoverable without allocating inside //go:nosplit frames.
var (
	rtErrSendOnClosedChan any = plainError("send on closed channel")
	rtErrCloseNilChan     any = plainError("close of nil channel")
	rtErrCloseClosedChan  any = plainError("close of closed channel")
	rtErrMakeChanSize     any = plainError("makechan: size out of range")
)

//go:noinline
//go:nosplit
func rtPanicSendClosed() {
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&rtErrSendOnClosedChan)))
}

//go:noinline
//go:nosplit
func rtPanicCloseNil() {
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&rtErrCloseNilChan)))
}

//go:noinline
//go:nosplit
func rtPanicCloseClosed() {
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&rtErrCloseClosedChan)))
}

//go:noinline
//go:nosplit
func rtPanicMakeChanSize() {
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&rtErrMakeChanSize)))
}

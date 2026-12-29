//go:build llgo && embedded && sched_none

package runtime

// Bare-metal -scheduler=none channel panic traps avoid package-init convT
// boxing of unused channel error strings so tiny SRAM MCUs (such as AVR with
// 2 KiB RAM) do not pull allocator and error RTTI into runtime.init.

//go:noinline
//go:nosplit
func rtPanicSendClosed() {
	rtFatalWrite("panic: send on closed channel\n")
	osExit(2)
}

//go:noinline
//go:nosplit
func rtPanicCloseNil() {
	rtFatalWrite("panic: close of nil channel\n")
	osExit(2)
}

//go:noinline
//go:nosplit
func rtPanicCloseClosed() {
	rtFatalWrite("panic: close of closed channel\n")
	osExit(2)
}

//go:noinline
//go:nosplit
func rtPanicMakeChanSize() {
	rtFatalWrite("panic: makechan: size out of range\n")
	osExit(2)
}

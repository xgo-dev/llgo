package main

import (
	"runtime"
	_ "unsafe"
)

//go:linkname cOuter C.probe_outer
func cOuter()

//go:linkname cInner C.probe_inner
func cInner()

//go:linkname cCanaries C.probe_canaries
func cCanaries() uint32

//go:linkname currentG runtime.rtCurrentGoid
func currentG() uint64

//go:linkname callbackStep runtime.rtCgoCallbackStep
func callbackStep() bool

func record(event string) {
	println(event, "g", currentG(), "canaries", cCanaries())
}

//export probe_middle
func middle() {
	record("MIDDLE_ENTER")
	cInner()
	record("MIDDLE_RETURN")
}

//export probe_c_return
func cReturn(level uint32, ok uint32) {
	println("C_RETURN", level, "g", currentG(), "canaries", cCanaries(), "ok", ok)
}

//export probe_wait
func wait() {
	record("WAIT_ENTER")
	println("STEP_RAN", callbackStep())
	record("WAIT_RETURN")
}

func main() {
	done := make(chan struct{})
	go func() {
		record("WORKER_ENTER")
		go func() { record("PRODUCER") }()
		cOuter()
		record("WORKER_RETURN")
		close(done)
	}()
	<-done
	runtime.Gosched()
	record("MAIN_DONE")
}

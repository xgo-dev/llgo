package main

import (
	"runtime"
	"sync/atomic"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
)

//go:linkname cTaskEntry C.probe_task_entry
func cTaskEntry() unsafe.Pointer

//go:linkname cCanaryOk C.probe_canary_ok
func cCanaryOk() uint32

//export probe_yield_go
func probe_yield_go() {
	if !vendortask.Active() {
		println("FAIL: yield outside task")
		return
	}
	if !vendortask.Yield() {
		println("FAIL: yield returned false")
	}
	if cCanaryOk() == 0 {
		println("FAIL: C canary corrupted at yield")
	}
}

var yieldCount atomic.Uint32

//export probe_sleep_go
func probe_sleep_go(ns uint32) {
	if vendortask.Active() {
		yieldCount.Add(1)
		println("SLEEP_REQ", ns, "active", vendortask.Active())
		vendortask.Sleep(int64(ns))
		println("SLEEP_DONE", ns, "canary", cCanaryOk())
	}
}

func main() {
	println("vtask: start")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 7; i++ {
			vendortask.Run(cTaskEntry(), unsafe.Pointer(uintptr(i+1)), 3584)
			println("TASK_RUN_DONE", i, "canary", cCanaryOk(), "active", vendortask.Active())
		}
	}()
	go func() {
		for i := 0; i < 8; i++ {
			println("PRODUCER", i)
			runtime.Gosched()
		}
	}()
	<-done
	println("vtask: PASS", yieldCount.Load())
}

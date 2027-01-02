package main

import (
	"runtime"
	"sync/atomic"
	"unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
)

//go:linkname cTaskEntry C.probe_task_entry
func cTaskEntry() unsafe.Pointer

//go:linkname cResult C.probe_result
func cResult() uint32

var (
	producerEnabled atomic.Uint32
	producerRan     atomic.Uint32
)

//export probe_enable_producer
func probe_enable_producer() { producerEnabled.Store(1) }

//export probe_check_isr
func probe_check_isr(ok *uint32) {
	if producerRan.Load() == 0 {
		*ok = 1
	} else {
		*ok = 0
	}
}

//export probe_check_after
func probe_check_after(ok *uint32) {
	if producerRan.Load() != 0 {
		*ok = 1
	} else {
		*ok = 0
	}
}

func main() {
	println("isr-vtask: start")
	go func() {
		for producerEnabled.Load() == 0 {
			runtime.Gosched()
		}
		producerRan.Store(1)
	}()
	done := make(chan struct{})
	go func() {
		vendortask.Run(cTaskEntry(), nil, 4096)
		close(done)
	}()
	<-done
	r := cResult()
	if r == 3 {
		println("isr-vtask: PASS", r)
	} else {
		println("isr-vtask: FAIL", r)
	}
}

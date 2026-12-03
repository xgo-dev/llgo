package main

import (
	"runtime"
	"syscall"
)

type object struct{ pad [256]byte }

var observed = make(chan bool, 32)

func observe(*object) {
	value, ok := syscall.Getenv("LLGO_WASI_TEST_ENV")
	observed <- ok && value == "old=value"
}

// Keep object pointers out of the registration goroutine's caller frame.
// The collector conservatively scans the Wasm stack.
//
//go:noinline
func registerObject() {
	runtime.SetFinalizer(new(object), observe)
}

// Use the WASI clock directly so importing time cannot make the test's
// environment snapshot reachable independently of the finalizer.
func nowMicros() int64 {
	var tv syscall.Timeval
	if err := syscall.Gettimeofday(&tv); err != nil {
		panic(err)
	}
	return tv.Sec*1_000_000 + int64(tv.Usec)
}

func main() {
	registered := make(chan struct{})
	go func() {
		for range cap(observed) {
			registerObject()
		}
		close(registered)
	}()
	<-registered
	// A WASI finalizer runs on a host-scheduled worker. A fixed number of
	// collections can finish before that worker gets a chance to run.
	deadline := nowMicros() + 5_000_000
	for nowMicros() < deadline {
		runtime.GC()
		runtime.Gosched()
		select {
		case ok := <-observed:
			if !ok {
				panic("finalizer lost the WASI environment")
			}
			println("finalizer environment lookup ok")
			return
		default:
		}
	}
	panic("finalizer did not run")
}

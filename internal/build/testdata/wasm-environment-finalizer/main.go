package main

import (
	"runtime"
	"syscall"
)

type object struct{ pad [256]byte }

var observed = make(chan bool, 8)

func observe(*object) {
	value, ok := syscall.Getenv("LLGO_WASI_TEST_ENV")
	observed <- ok && value == "old=value"
}

func main() {
	registered := make(chan struct{})
	go func() {
		for range cap(observed) {
			runtime.SetFinalizer(new(object), observe)
		}
		close(registered)
	}()
	<-registered
	for range 128 {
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

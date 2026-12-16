package main

import "unsafe"

//go:linkname park llgo.park
func park(unsafe.Pointer)

var wait, continued bool
var calls, caught int

//go:noinline
func raise() {
	calls++
	panic(73)
}

//go:noinline
func f(wait bool) {
	defer raise()
	if wait {
		park(nil)
	}
}

func catch() { caught, _ = recover().(int) }

func outer() {
	defer catch()
	f(wait)
	continued = true
}

func worker(done chan struct{}) {
	outer()
	close(done)
}

func main() {
	done := make(chan struct{})
	go worker(done)
	<-done
	println(calls, caught, continued)
}

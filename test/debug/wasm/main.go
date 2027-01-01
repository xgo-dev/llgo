package main

/*
#include <stdint.h>
extern int32_t llgo_debug_cpp_probe(int32_t input);
extern int32_t llgo_debug_grow_memory(void);
*/
import "C"

import (
	"runtime"
	"time"
)

func cppProbe(v int32) int32 {
	return int32(C.llgo_debug_cpp_probe(C.int32_t(v)))
}

func growMemory() int32 {
	return int32(C.llgo_debug_grow_memory())
}

//go:noinline
func debugWaiter(depth int, ready chan<- bool, release <-chan bool, done chan<- bool) {
	local := [4]int{depth, depth + 11, depth + 22, depth + 33}
	index := depth & 3
	local[index] += 100
	if depth != 0 {
		debugWaiter(depth-1, ready, release, done)
		if local[index] != depth+index*11+100 {
			panic("parked local changed")
		}
		return
	}
	{
		scoped := [4]int{depth + 71, depth + 72, depth + 73, depth + 74}
		scoped[index] += 17
		ready <- true
		<-release
		checkScoped(scoped)
	}
	if local[index] != depth+index*11+100 {
		panic("parked local changed")
	}
	done <- true
}

//go:noinline
func checkScoped(value [4]int) {
	if value != [4]int{88, 72, 73, 74} {
		panic("parked scoped local changed")
	}
}

//go:noinline
func debugRecoveredWaiter(ready chan<- bool, release <-chan bool, done chan<- bool) {
	defer func() {
		ready <- true
		<-release
		done <- true
	}()
	defer func() { recover() }()
	debugPanicLeaf()
}

//go:noinline
func debugPanicLeaf() { panic("parked panic snapshot") }

func main() {
	prepareDebugViews()
	baseG := runtime.NumGoroutine()
	ready, release, done := make(chan bool, 2), make(chan bool), make(chan bool, 2)
	spawnDebugG(func() { debugWaiter(3, ready, release, done) })
	spawnDebugG(func() { debugWaiter(4, ready, release, done) })
	<-ready
	<-ready
	spawnDebugG(func() { debugRecoveredWaiter(ready, release, done) })
	<-ready
	if growMemory() == 0 {
		panic("debug fixture memory did not grow")
	}
	runtime.GC()
	if cppProbe(14) != 21 {
		panic("debug probe returned the wrong value")
	}
	checkDebugViews()
	close(release)
	<-done
	<-done
	<-done
	// Wait for the senders to return and retire their runtime records before
	// the second debugger snapshot checks that they were removed.
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; runtime.NumGoroutine() > baseG && time.Now().Before(deadline); i++ {
		if i < 16 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	if runtime.NumGoroutine() > baseG {
		panic("debug waiter goroutines did not exit")
	}
	runtime.GC()
	if cppProbe(14) != 21 {
		panic("debug cleanup probe returned the wrong value")
	}
	println("wasm debug ok")
}

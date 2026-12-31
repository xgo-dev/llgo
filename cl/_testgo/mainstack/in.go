// Main-fiber stack/panic fixture for the C3 6 KiB goroutine-stack build.
//
// It recurses through noinline frames with a guarded swap at every level,
// then panics at the deepest point. Run with -goroutine-stack-size 6144
// (the C3 net/http build's stack size) it exercises the main fiber's deep
// stack and the early-panic stack scanner; the stack guard must not fire on
// this bounded recursion.
package main

import "runtime"

//go:noinline
func deep(n int) int {
	runtime.Gosched()
	if n == 0 {
		panic("mainstack")
	}
	return deep(n-1) + 1
}

func main() {
	println("start")
	deep(64)
}

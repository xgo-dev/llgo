// Command esp-c3-fiberpool is a C3 flash runtime probe for the 12 KiB main
// stack and the 80 KiB fiber stack pool (one main slot + eleven 6 KiB
// singles at -goroutine-stack-size 6144): main-stack recursion, more than
// twelve concurrent goroutines (heap fallback), and a final panic.
package main

import (
	"runtime"
	"time"
)

//go:noinline
func recurse(n int, acc int) int {
	var buf [64]byte
	buf[0] = byte(n)
	runtime.Gosched()
	if n == 0 {
		return acc + int(buf[0])
	}
	return recurse(n-1, acc+int(buf[0]))
}

func main() {
	println("c3pool: start")
	println("c3pool: main-stack recursion", recurse(48, 0))

	const n = 13
	start := make(chan struct{})
	done := make(chan int, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			<-start
			time.Sleep(5 * time.Millisecond)
			done <- i
		}(i)
	}
	time.Sleep(20 * time.Millisecond)
	close(start)
	sum := 0
	for i := 0; i < n; i++ {
		sum += <-done
	}
	println("c3pool: fallback goroutines", n, "sum", sum)
	panic("c3pool-panic")
}

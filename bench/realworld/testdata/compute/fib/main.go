package main

import (
	"flag"
	"fmt"
	"time"
)

//go:noinline
func fib(n int) int64 {
	if n < 2 {
		return int64(n)
	}
	return fib(n-1) + fib(n-2)
}

func main() {
	n := flag.Int("n", 40, "fibonacci argument")
	flag.Parse()

	_ = fib(20)
	start := time.Now()
	chk := fib(*n)
	elapsed := time.Since(start).Nanoseconds()
	fmt.Printf("{\"elapsed_ns\":%d,\"ops\":1,\"checksum\":%d}\n", elapsed, chk)
}

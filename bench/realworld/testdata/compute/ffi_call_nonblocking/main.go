package main

/*
#cgo nocallback c_ffi_step
#include <stdint.h>
int64_t c_ffi_step(int64_t x);
*/
import "C"

import (
	"flag"
	"fmt"
	"time"
)

//go:noinline
func runFFI(n int64) int64 {
	var acc C.int64_t = 42
	for i := int64(0); i < n; i++ {
		acc = C.c_ffi_step(acc)
	}
	return int64(acc)
}

func main() {
	n := flag.Int64("n", 5000000, "FFI call count")
	flag.Parse()

	_ = runFFI(1000)
	start := time.Now()
	chk := runFFI(*n)
	elapsed := time.Since(start).Nanoseconds()
	fmt.Printf("{\"elapsed_ns\":%d,\"ops\":%d,\"checksum\":%d}\n", elapsed, *n, chk)
}

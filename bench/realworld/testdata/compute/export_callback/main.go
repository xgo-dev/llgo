package main

/*
#include <stdint.h>
int32_t c_run_callback_loop(int64_t n);
*/
import "C"

import (
	"flag"
	"fmt"
	"time"
)

//export GoPureLeafCallback
func GoPureLeafCallback(a, b C.int32_t) C.int32_t {
	return (a*3 + b) ^ 0x5a5a
}

func main() {
	n := flag.Int64("n", 2000000, "callback call count")
	flag.Parse()

	_ = C.c_run_callback_loop(1000)
	start := time.Now()
	chk := int64(C.c_run_callback_loop(C.int64_t(*n)))
	elapsed := time.Since(start).Nanoseconds()
	fmt.Printf("{\"elapsed_ns\":%d,\"ops\":%d,\"checksum\":%d}\n", elapsed, *n, chk)
}

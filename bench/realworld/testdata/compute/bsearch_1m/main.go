package main

import (
	"flag"
	"fmt"
	"time"
)

//go:noinline
func bsearch(xs []int64, target int64) int {
	i, j := 0, len(xs)
	for i < j {
		h := int(uint(i+j) >> 1)
		if xs[h] < target {
			i = h + 1
		} else {
			j = h
		}
	}
	return i
}

//go:noinline
func runLookups(xs []int64, n int) int64 {
	var state uint64 = 0x123456789abcdef0
	var acc int64
	for k := 0; k < n; k++ {
		state = state*6364136223846793005 + 1442695040888963407
		target := int64((state >> 33) % 3000000)
		acc += int64(bsearch(xs, target))
	}
	return acc
}

func main() {
	lookups := flag.Int("n", 5000000, "binary search lookups")
	flag.Parse()

	const arraySize = 1000000
	xs := make([]int64, arraySize)
	for i := range xs {
		xs[i] = int64(i)*3 + 1
	}

	_ = runLookups(xs, 1000)
	start := time.Now()
	chk := runLookups(xs, *lookups)
	elapsed := time.Since(start).Nanoseconds()
	fmt.Printf("{\"elapsed_ns\":%d,\"ops\":%d,\"checksum\":%d}\n", elapsed, *lookups, chk)
}

package main

import "time"

const size = 2 << 20 // 2 MiB

func main() {
	println("psram: start")
	buf := make([]byte, size)
	for round := 0; round < 3; round++ {
		start := time.Now()
		for i := range buf {
			buf[i] = byte(i*7 + round)
		}
		writeMs := time.Since(start).Milliseconds()
		start = time.Now()
		var sum uint32
		for i, b := range buf {
			sum += uint32(b) ^ uint32(i)
		}
		readMs := time.Since(start).Milliseconds()
		println("psram: round", round, "write_ms", int(writeMs), "read_ms", int(readMs), "sum", int(sum))
	}
	println("psram: DONE")
}

// Command esp-hello-s3 exercises the esp32s3 bare-metal runtime: goroutines,
// channels, timers, recover and Go's print formatting. It needs no
// peripherals, so it doubles as the esp -emu smoke program
// (cl.TestS3HelloGolden).
//
// Build: llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"fmt"
	"time"
)

func worker(id int, ch chan int) {
	for i := 0; i < 3; i++ {
		ch <- id*10 + i
		time.Sleep(10 * time.Millisecond)
	}
}

func mayPanic() (recovered any) {
	defer func() { recovered = recover() }()
	panic("boom")
}

func main() {
	println("esp-hello-s3: runtime smoke, no esp-idf")

	ch := make(chan int, 2)
	go worker(1, ch)
	go worker(2, ch)
	sum := 0
	for i := 0; i < 6; i++ {
		sum += <-ch
	}
	println("worker sum:", sum)

	fmt.Println("recover:", mayPanic())

	start := time.Now()
	time.Sleep(20 * time.Millisecond)
	println("timer fired:", time.Since(start) >= 15*time.Millisecond)

	println("esp-hello-s3: done")
}

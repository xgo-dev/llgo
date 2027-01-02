// esp-sleep-s31: bare-metal runtime sleep/goroutine regression demo for
// ESP32-S31. It exercises time.Sleep, Gosched, and a concurrent sleeper
// goroutine under the default bare-metal runtime.
package main

import (
	"runtime"
	"time"
)

func main() {
	println("esp-sleep-s31: start")
	done := make(chan struct{})
	go func() {
		for i := 0; i < 5000; i++ {
			time.Sleep(time.Millisecond)
		}
		println("esp-sleep-s31: ticker done")
		close(done)
	}()
	time.Sleep(10 * time.Millisecond)
	println("esp-sleep-s31: 10ms done")
	runtime.Gosched()
	println("esp-sleep-s31: 100ms begin")
	time.Sleep(100 * time.Millisecond)
	println("esp-sleep-s31: 100ms done")
	<-done
	println("esp-sleep-s31: all done")
}

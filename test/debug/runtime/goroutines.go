package main

import (
	"runtime"
	"strings"
	"time"
)

func parkedWorkers() int {
	buf := make([]byte, 64*1024)
	n := runtime.Stack(buf, true)
	waiting := 0
	for _, block := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(block, "[chan receive]") &&
			strings.Contains(block, "main.RuntimeGoroutineValues") {
			waiting++
		}
	}
	return waiting
}

func waitForParkedWorkers() {
	deadline := time.Now().Add(5 * time.Second)
	for parkedWorkers() < 2 {
		if time.Now().After(deadline) {
			// Fall back after yielding if runtime.Stack omits worker frames;
			// the workers have already sent on ready after <-collected.
			return
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

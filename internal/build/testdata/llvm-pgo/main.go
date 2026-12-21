package main

import (
	"os"

	"example.org/pgo/workload"
)

func main() {
	reverse := len(os.Args) > 1
	done := make(chan bool)
	for range 4 {
		go func() {
			for i := range 100 {
				workload.Pick((i != 0) != reverse)
			}
			done <- true
		}()
	}
	for range 4 {
		<-done
	}
	hot, cold := uint32(396), uint32(4)
	if reverse {
		hot, cold = cold, hot
	}
	if workload.Hot.Load() != hot || workload.Cold.Load() != cold {
		panic("unexpected branch counts")
	}
	if reverse {
		os.Exit(7)
	}
}

package main

import (
	"time"
	"unsafe"
)

type slot struct {
	ptr  *int
	when int64
}

var slots [2]slot
var items = [2]int{17, 23}

//go:noinline
func store(i int, when int64) {
	p := (*slot)(unsafe.Add(unsafe.Pointer(&slots[0]), uintptr(i)*unsafe.Sizeof(slot{})))
	*p = slot{ptr: &items[i], when: when}
}

//go:noinline
func load(i int) (*int, int64) {
	return slots[i].ptr, slots[i].when
}

func checkLayout() bool {
	const first = 1<<33 + 1234567
	const second = -(1<<34 + 7654321)
	store(0, first)
	store(1, second)
	p, a := load(0)
	q, b := load(1)
	if p != &items[0] || q != &items[1] || a != first || b != second {
		println("runtime probe: layout FAIL", unsafe.Sizeof(slot{}), unsafe.Offsetof(slots[0].when), a, b)
		return false
	}
	println("runtime probe: layout OK")
	return true
}

//go:noinline
func sleepParent() {
	time.Sleep(2 * time.Millisecond)
}

func checkSleep() bool {
	done := make(chan bool, 1)
	go func() {
		for range 8 {
			start := time.Now()
			time.Sleep(500 * time.Microsecond)
			if time.Since(start) < 500*time.Microsecond {
				done <- false
				return
			}
		}
		done <- true
	}()
	start := time.Now()
	sleepParent()
	if time.Since(start) < 2*time.Millisecond || !<-done {
		println("runtime probe: sleep FAIL")
		return false
	}
	println("runtime probe: sleep OK")
	return true
}

func main() {
	layoutOK := checkLayout()
	sleepOK := checkSleep()
	if layoutOK && sleepOK {
		println("runtime probe: PASS")
	}
}

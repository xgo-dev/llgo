package main

import (
	"runtime"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/_demo/esp-runtime-c3/roundtrip"
)

type slot struct {
	ptr  *int
	when int64
}

type floatSlot struct {
	b byte
	f float64
}

type complexSlot struct {
	b byte
	z complex128
}

type innerSlot struct {
	b byte
	n int64
}

type nestedSlot struct {
	b byte
	i innerSlot
}

type zeroSlot struct {
	a byte
	z struct{}
	n int64
}

var slots [2]slot
var items = [2]int{17, 23}
var gcSlots [2]slot
var fpGlobal floatSlot
var cGlobal complexSlot
var nGlobal nestedSlot
var zGlobal zeroSlot

//go:noinline
func store(i int, when int64) {
	p := (*slot)(unsafe.Add(unsafe.Pointer(&slots[0]), uintptr(i)*unsafe.Sizeof(slot{})))
	*p = slot{ptr: &items[i], when: when}
}

//go:noinline
func load(i int) (*int, int64) {
	return slots[i].ptr, slots[i].when
}

//go:noinline
func echoFloat(v floatSlot) floatSlot {
	fpGlobal = v
	return fpGlobal
}

//go:noinline
func echoComplex(v complexSlot) complexSlot {
	cGlobal = v
	return cGlobal
}

//go:noinline
func echoNested(v nestedSlot) nestedSlot {
	nGlobal = v
	return nGlobal
}

//go:noinline
func echoZero(v zeroSlot) zeroSlot {
	zGlobal = v
	return zGlobal
}

//go:noinline
func makeInt(v int) *int {
	p := new(int)
	*p = v
	return p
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
	if unsafe.Sizeof(slot{}) != 12 || unsafe.Offsetof(slot{}.when) != 4 || unsafe.Sizeof([2]slot{}) != 24 {
		println("runtime probe: layout FAIL size", unsafe.Sizeof(slot{}), unsafe.Sizeof([2]slot{}))
		return false
	}
	if unsafe.Sizeof(floatSlot{}) != 12 || unsafe.Offsetof(floatSlot{}.f) != 4 ||
		unsafe.Sizeof(complexSlot{}) != 20 || unsafe.Offsetof(complexSlot{}.z) != 4 ||
		unsafe.Sizeof(nestedSlot{}) != 16 || unsafe.Offsetof(nestedSlot{}.i) != 4 ||
		unsafe.Sizeof(zeroSlot{}) != 12 || unsafe.Offsetof(zeroSlot{}.z) != 1 || unsafe.Offsetof(zeroSlot{}.n) != 4 {
		println("runtime probe: layout FAIL aggregate sizes")
		return false
	}
	f := echoFloat(floatSlot{b: 7, f: -1.25e100})
	if f.b != 7 || f.f != -1.25e100 {
		println("runtime probe: layout FAIL float")
		return false
	}
	wantZ := complex(1.5, -2.25)
	c := echoComplex(complexSlot{b: 9, z: wantZ})
	if c.b != 9 || c.z != wantZ {
		println("runtime probe: layout FAIL complex")
		return false
	}
	n := echoNested(nestedSlot{b: 3, i: innerSlot{b: 5, n: -1<<36 - 9}})
	if n.b != 3 || n.i.b != 5 || n.i.n != -1<<36-9 {
		println("runtime probe: layout FAIL nested")
		return false
	}
	z := echoZero(zeroSlot{a: 4, n: 1<<35 + 6})
	if z.a != 4 || z.n != 1<<35+6 {
		println("runtime probe: layout FAIL zero")
		return false
	}
	rtItem := 77
	rt := roundtrip.Echo(roundtrip.Pair{Ptr: &rtItem, N: 1<<37 + 8})
	if rt.Ptr != &rtItem || rt.N != 1<<37+8 || roundtrip.Last.Ptr != &rtItem || roundtrip.Last.N != rt.N {
		println("runtime probe: layout FAIL cross-package")
		return false
	}
	println("runtime probe: layout OK")
	return true
}

//go:noinline
func seedGC() {
	gcSlots[0] = slot{ptr: makeInt(111), when: 1}
	gcSlots[1] = slot{ptr: makeInt(222), when: 1<<33 + 5}
}

//go:noinline
func scrubStack(n int) byte {
	var b [128]byte
	for i := range b {
		b[i] = 1
	}
	if n > 0 {
		return scrubStack(n-1) | b[n%len(b)]
	}
	return b[0]
}

func checkGC() bool {
	seedGC()
	_ = scrubStack(16)
	runtime.GC()
	for i := range 128 {
		g := make([]byte, 32)
		g[0] = byte(i)
		g[len(g)-1] = byte(i ^ 0x5a)
		_ = g
	}
	runtime.GC()
	runtime.GC()
	if gcSlots[0].ptr == nil || gcSlots[1].ptr == nil ||
		*gcSlots[0].ptr != 111 || *gcSlots[1].ptr != 222 || gcSlots[1].when != 1<<33+5 {
		println("runtime probe: gc FAIL", gcSlots[0].ptr, gcSlots[1].ptr)
		return false
	}
	println("runtime probe: gc OK")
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
	gcOK := checkGC()
	sleepOK := checkSleep()
	if layoutOK && gcOK && sleepOK {
		println("runtime probe: PASS")
	}
}

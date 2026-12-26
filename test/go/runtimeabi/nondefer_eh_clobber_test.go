package runtimeabi

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

type ehClobberBox struct {
	id   int
	tag  string
	next *ehClobberBox
	buf  [4]*int
}

var ehClobberSink atomic.Int64

//go:noinline
func ehClobberStack(depth int) int {
	var poison [32]uintptr
	for i := range poison {
		poison[i] = 0xdeadbeefdeadbeef ^ uintptr(depth+i)
	}
	acc := int(poison[depth&31])
	if depth > 0 {
		acc ^= ehClobberStack(depth - 1)
	}
	ehClobberSink.Add(int64(acc))
	return acc
}

//go:noinline
func ehMakeLiveBox(id int, tag string) *ehClobberBox {
	v0, v1, v2, v3 := id+1, id+2, id+3, id+4
	return &ehClobberBox{
		id:   id,
		tag:  tag,
		next: &ehClobberBox{id: id * 10, tag: tag + "-inner"},
		buf:  [4]*int{&v0, &v1, &v2, &v3},
	}
}

//go:noinline
func ehNonDeferLeafPanic(b1, b2 *ehClobberBox, msg string) int {
	local := ehMakeLiveBox(b1.id+b2.id, msg)
	runtime.GC()
	if local.id >= 0 {
		panic(msg)
	}
	return local.id + b1.id + b2.id
}

//go:noinline
func ehNonDeferMid(depth int, p *ehClobberBox, msg string) int {
	a := ehMakeLiveBox(depth*100+1, "midA")
	b := ehMakeLiveBox(depth*100+2, "midB")
	s := []*ehClobberBox{p, a, b}
	var res int
	if depth <= 0 {
		res = ehNonDeferLeafPanic(s[0], s[1], msg)
	} else {
		res = ehNonDeferMid(depth-1, a, msg)
	}
	return res + b.id + *a.buf[0]
}

//go:noinline
func ehDeferRecoverWithOwnRoots(seed int, msg string) (got string, keptID int) {
	ownA := ehMakeLiveBox(seed, "ownA")
	ownB := ehMakeLiveBox(seed+1, "ownB")
	defer func() {
		ehClobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				got = s
			}
		}
		ehClobberStack(64)
		runtime.GC()
		keptID = ownA.id + ownA.next.id + *ownA.buf[2] + ownB.id + *ownB.buf[3]
	}()
	_ = ehNonDeferMid(4, ownA, msg)
	return "no-panic", ownB.id
}

//go:noinline
func ehDeferRecoverNoOwnRoots(seed int) (ok int) {
	defer func() {
		ehClobberStack(64)
		runtime.GC()
		if r := recover(); r == "boom-no-roots" {
			ok = seed + 100
		}
		ehClobberStack(64)
		runtime.GC()
	}()
	if seed > 0 {
		_ = ehNonDeferMid(4, ehMakeLiveBox(seed, "seed"), "boom-no-roots")
	}
	return -1
}

//go:noinline
func ehNestedDeferPanicRecover(seed int) (got string, kept int) {
	outer := ehMakeLiveBox(seed, "outer")
	defer func() {
		ehClobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				got = s
			}
			kept = outer.id + outer.next.id
		}
		ehClobberStack(64)
		runtime.GC()
	}()
	defer func() {
		ehClobberStack(48)
		runtime.GC()
		_ = ehNonDeferMid(3, outer, "nested-inner")
	}()
	_ = ehNonDeferMid(3, outer, "nested-outer")
	return "unreachable", 0
}

//go:noinline
func ehNonDeferGoexit(depth int, p *ehClobberBox) int {
	a := ehMakeLiveBox(depth+50, "goexit")
	if depth <= 0 {
		runtime.Goexit()
	}
	return ehNonDeferGoexit(depth-1, a) + p.id
}

//go:noinline
func ehCoroNonDeferMid(depth int, ch chan int, p *ehClobberBox) int {
	a := ehMakeLiveBox(depth+700, "coroMid")
	if depth <= 0 {
		v := <-ch
		return ehNonDeferMid(3, a, fmt.Sprintf("coro-boom-%d", v))
	}
	return ehCoroNonDeferMid(depth-1, ch, a) + p.id
}

//go:noinline
func ehCoroDeferRecover(ch chan int, withRoots bool) (got string, kept int) {
	if withRoots {
		keep := ehMakeLiveBox(33, "coroKeep")
		defer func() {
			ehClobberStack(64)
			runtime.GC()
			if r := recover(); r != nil {
				if s, ok := r.(string); ok {
					got = s
				}
				kept = keep.id + keep.next.id
			}
			ehClobberStack(64)
			runtime.GC()
		}()
		_ = ehCoroNonDeferMid(2, ch, keep)
		return "no-panic", 0
	}
	defer func() {
		ehClobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				got = s
			}
		}
		ehClobberStack(64)
		runtime.GC()
	}()
	_ = ehCoroNonDeferMid(2, ch, ehMakeLiveBox(44, "tmp"))
	return "no-panic", 0
}

func TestNonDeferShadowEHStackClobberAndGC(t *testing.T) {
	if gotA, keptA := ehDeferRecoverWithOwnRoots(10, "boom-with-roots"); gotA != "boom-with-roots" || keptA != 149 {
		t.Fatalf("Case A = (%q, %d), want (boom-with-roots, 149)", gotA, keptA)
	}
	if gotB := ehDeferRecoverNoOwnRoots(7); gotB != 107 {
		t.Fatalf("Case B = %d, want 107", gotB)
	}
	if gotN, keptN := ehNestedDeferPanicRecover(55); gotN != "nested-inner" || keptN != 605 {
		t.Fatalf("Nested = (%q, %d), want (nested-inner, 605)", gotN, keptN)
	}

	var wg sync.WaitGroup
	stopGC, gcDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gcDone)
		for range 40 {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()
	for w := range 8 {
		wg.Add(2)
		wid := w
		go func() {
			defer wg.Done()
			if g, k := ehDeferRecoverWithOwnRoots(20+wid, "g-roots"); g != "g-roots" || k <= 0 {
				panic("goroutine Case A failed")
			}
			if ehDeferRecoverNoOwnRoots(wid+1) != wid+101 {
				panic("goroutine Case B failed")
			}
		}()
		go func() {
			defer func() {
				ehClobberStack(48)
				runtime.GC()
				wg.Done()
			}()
			_ = ehNonDeferGoexit(4, ehMakeLiveBox(wid, "gx"))
		}()
	}
	wg.Wait()
	close(stopGC)
	<-gcDone

	ch1, res1 := make(chan int), make(chan string, 1)
	go func() {
		s, k := ehCoroDeferRecover(ch1, true)
		res1 <- fmt.Sprintf("%s:%d", s, k)
	}()
	ch1 <- 1
	if got := <-res1; got != "coro-boom-1:363" {
		t.Fatalf("Coro Case A = %q, want coro-boom-1:363", got)
	}

	ch2, res2 := make(chan int), make(chan string, 1)
	go func() {
		s, _ := ehCoroDeferRecover(ch2, false)
		res2 <- s
	}()
	ch2 <- 2
	if got := <-res2; got != "coro-boom-2" {
		t.Fatalf("Coro Case B = %q, want coro-boom-2", got)
	}
	runtime.GC()
}

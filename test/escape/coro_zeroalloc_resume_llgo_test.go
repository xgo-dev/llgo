//go:build llgo && !wasm && !baremetal && !nogc

package escape

import (
	"runtime"
	"testing"
)

type coroGCNode struct {
	id   int
	tag  string
	next *coroGCNode
}

type coroGCPtrPair struct {
	p   *int
	tag int
}

//go:noinline
func coroWrapRecvInt(ch chan int) int { return <-ch }

//go:noinline
func coroInnerLoopZero(c1, c2 chan int, n int) int {
	acc := 0
	for range n {
		v := <-c1
		acc += v
		c2 <- v + 1
	}
	return acc
}

//go:noinline
func coroOuterWrapZero(depth int, c1, c2 chan int, n int) int {
	if depth <= 0 {
		return coroInnerLoopZero(c1, c2, n)
	}
	return coroOuterWrapZero(depth-1, c1, c2, n)
}

func coroChurnGC(seed int) {
	for i := range 8 {
		b := make([]byte, 128)
		b[0] = byte(seed + i)
	}
	runtime.GC()
}

//go:noinline
func coroChainPtr(depth int, ch chan *coroGCNode) *coroGCNode {
	if depth <= 0 {
		n := <-ch
		coroChurnGC(n.id)
		return n
	}
	return coroChainPtr(depth-1, ch)
}

//go:noinline
func coroChainPair(depth int, ch chan coroGCPtrPair) coroGCPtrPair {
	if depth <= 0 {
		p := <-ch
		coroChurnGC(p.tag)
		return p
	}
	return coroChainPair(depth-1, ch)
}

//go:noinline
func coroChainSlice(depth int, ch chan []*int) []*int {
	if depth <= 0 {
		s := <-ch
		coroChurnGC(len(s))
		return s
	}
	return coroChainSlice(depth-1, ch)
}

//go:noinline
func coroChainAny(depth int, ch chan any) any {
	if depth <= 0 {
		a := <-ch
		coroChurnGC(7)
		return a
	}
	return coroChainAny(depth-1, ch)
}

func TestCoroZeroAllocResumeAndDeepGC(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	// 1a. pingpong zero-alloc resumes
	const iters = 200
	c1, c2, done := make(chan int), make(chan int), make(chan int, 1)
	go func() {
		s := 0
		for range iters {
			v := coroWrapRecvInt(c1)
			s += v
			c2 <- v + 1
		}
		done <- s
	}()
	for i := range 4 {
		c1 <- i
		<-c2
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	for i := 4; i < iters; i++ {
		c1 <- i
		<-c2
	}
	runtime.ReadMemStats(&m1)
	<-done
	if m1.Mallocs != m0.Mallocs {
		t.Fatalf("pingpong allocated %d heap objects across %d resumes, want 0", m1.Mallocs-m0.Mallocs, iters-4)
	}

	// 1b. gosched zero-alloc resumes
	gDone := make(chan struct{}, 2)
	var gDelta uint64
	go func() {
		for range 4 {
			runtime.Gosched()
		}
		var b0, b1 runtime.MemStats
		runtime.ReadMemStats(&b0)
		for range iters - 4 {
			runtime.Gosched()
		}
		runtime.ReadMemStats(&b1)
		gDelta = b1.Mallocs - b0.Mallocs
		gDone <- struct{}{}
	}()
	go func() {
		for range iters {
			runtime.Gosched()
		}
		gDone <- struct{}{}
	}()
	<-gDone
	<-gDone
	if gDelta != 0 {
		t.Fatalf("gosched allocated %d heap objects, want 0", gDelta)
	}

	// 1c. outerWrap(8)->innerLoop zero-alloc resumes
	oc1, oc2, odone := make(chan int), make(chan int), make(chan int, 1)
	go func() { odone <- coroOuterWrapZero(8, oc1, oc2, iters) }()
	for i := range 4 {
		oc1 <- i
		<-oc2
	}
	var o0, o1 runtime.MemStats
	runtime.ReadMemStats(&o0)
	for i := 4; i < iters; i++ {
		oc1 <- i
		<-oc2
	}
	runtime.ReadMemStats(&o1)
	<-odone
	if o1.Mallocs != o0.Mallocs {
		t.Fatalf("outerWrap(8)->innerLoop allocated %d heap objects, want 0", o1.Mallocs-o0.Mallocs)
	}

	// 2. Deep depth-12 chains returning *node, ptrPair, []*int, any under forced GC.
	chPtr, resPtr := make(chan *coroGCNode), make(chan *coroGCNode, 1)
	go func() { resPtr <- coroChainPtr(12, chPtr) }()
	chPtr <- &coroGCNode{id: 202, tag: "root", next: &coroGCNode{id: 101, tag: "leaf"}}
	coroChurnGC(1)
	if n := <-resPtr; n == nil || n.id != 202 || n.next == nil || n.next.id != 101 {
		t.Fatalf("chainPtr corrupted: %+v", n)
	}

	chPair, resPair := make(chan coroGCPtrPair), make(chan coroGCPtrPair, 1)
	go func() { resPair <- coroChainPair(12, chPair) }()
	val := 777
	chPair <- coroGCPtrPair{p: &val, tag: 55}
	coroChurnGC(2)
	if p := <-resPair; p.p == nil || *p.p != 777 || p.tag != 55 {
		t.Fatalf("chainPair corrupted: %+v", p)
	}

	chSl, resSl := make(chan []*int), make(chan []*int, 1)
	go func() { resSl <- coroChainSlice(12, chSl) }()
	sA, sB := 314, 271
	chSl <- []*int{&sA, &sB}
	coroChurnGC(3)
	if sl := <-resSl; len(sl) != 2 || *sl[0] != 314 || *sl[1] != 271 {
		t.Fatalf("chainSlice corrupted: %v", sl)
	}

	chAny, resAny := make(chan any), make(chan any, 1)
	go func() { resAny <- coroChainAny(12, chAny) }()
	chAny <- &coroGCNode{id: 808, tag: "iface"}
	coroChurnGC(4)
	if an, ok := (<-resAny).(*coroGCNode); !ok || an.id != 808 {
		t.Fatalf("chainAny corrupted: %+v", an)
	}
}

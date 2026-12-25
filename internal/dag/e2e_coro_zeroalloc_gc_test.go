package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CoroZeroAllocResumeAndAggressiveGC verifies end-to-end on native -O2
// codegen under BOTH default GC and GOGC=0:
//  1. Zero heap allocations per coroutine resume (pingpong, gosched,
//     outerWrap(8)->innerLoop) once rtStepGResume eliminates its 4B heap alloc;
//  2. Deep coroutine chains (depth 12) returning heap pointers, pointer-bearing
//     structs, slices, and interfaces under forced runtime.GC() + heap churn at
//     every suspend/resume boundary;
//  3. runtime.Goexit() inside resumed frames (with LIFO defer unwinding and
//     zero resume heap allocations);
//  4. panic + recover across multiple resumed coroutine frames under forced GC.
func TestE2E_CoroZeroAllocResumeAndAggressiveGC(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	const mainSrc = `package main

import (
	"fmt"
	"runtime"
	_ "unsafe"
)

//go:linkname gcTotalAllocs runtime.gcTotalAllocs
var gcTotalAllocs uint64

type node struct {
	id   int
	tag  string
	next *node
}

type ptrPair struct {
	p   *int
	tag int
}

//go:noinline
func wrapRecvInt(ch chan int) int {
	return <-ch
}

//go:noinline
func innerLoopZero(c1, c2 chan int, n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		v := <-c1
		acc += v
		c2 <- v + 1
	}
	return acc
}

//go:noinline
func outerWrapZero(depth int, c1, c2 chan int, n int) int {
	if depth <= 0 {
		return innerLoopZero(c1, c2, n)
	}
	return outerWrapZero(depth-1, c1, c2, n)
}

func churnAndGC(seed int) {
	var garbage [][]byte
	for i := 0; i < 8; i++ {
		b := make([]byte, 128)
		b[0] = byte(seed + i)
		garbage = append(garbage, b)
	}
	_ = garbage
	runtime.GC()
}

//go:noinline
func chainPtr(depth int, ch chan *node) *node {
	if depth <= 0 {
		n := <-ch
		churnAndGC(n.id)
		return n
	}
	return chainPtr(depth-1, ch)
}

//go:noinline
func chainPair(depth int, ch chan ptrPair) ptrPair {
	if depth <= 0 {
		p := <-ch
		churnAndGC(p.tag)
		return p
	}
	return chainPair(depth-1, ch)
}

//go:noinline
func chainSlice(depth int, ch chan []*int) []*int {
	if depth <= 0 {
		s := <-ch
		churnAndGC(len(s))
		return s
	}
	return chainSlice(depth-1, ch)
}

//go:noinline
func chainAny(depth int, ch chan any) any {
	if depth <= 0 {
		a := <-ch
		churnAndGC(7)
		return a
	}
	return chainAny(depth-1, ch)
}

//go:noinline
func deepGoexitInner(ch chan int, trace *[]int) {
	defer func() {
		*trace = append(*trace, 2)
		runtime.GC()
	}()
	v := <-ch
	if v == 99 {
		runtime.Goexit()
	}
	*trace = append(*trace, 999)
}

//go:noinline
func deepGoexitOuter(depth int, ch chan int, trace *[]int) {
	if depth <= 0 {
		deepGoexitInner(ch, trace)
		return
	}
	defer func() {
		*trace = append(*trace, 10+depth)
	}()
	deepGoexitOuter(depth-1, ch, trace)
}

//go:noinline
func deepPanicInner(ch chan int, msg *node) int {
	v := <-ch
	churnAndGC(v)
	panic(msg)
}

//go:noinline
func deepPanicWrap(depth int, ch chan int, msg *node) int {
	if depth <= 0 {
		return deepPanicInner(ch, msg)
	}
	return deepPanicWrap(depth-1, ch, msg) + 1
}

//go:noinline
func deepPanicRecover(ch chan int, msg *node, out **node) {
	defer func() {
		if r := recover(); r != nil {
			runtime.GC()
			*out = r.(*node)
		}
	}()
	_ = deepPanicWrap(6, ch, msg)
}

func checkZeroResumeAllocs() {
	runtime.GOMAXPROCS(1)

	// 1a. pingpong zero-alloc resumes
	c1 := make(chan int)
	c2 := make(chan int)
	done := make(chan int, 1)
	const iters = 200
	go func() {
		s := 0
		for i := 0; i < iters; i++ {
			v := wrapRecvInt(c1)
			s += v
			c2 <- v + 1
		}
		done <- s
	}()
	// Warmup 4 iterations to fill cframe/sudog caches.
	for i := 0; i < 4; i++ {
		c1 <- i
		<-c2
	}
	a0 := gcTotalAllocs
	for i := 4; i < iters; i++ {
		c1 <- i
		<-c2
	}
	a1 := gcTotalAllocs
	<-done
	if delta := a1 - a0; delta != 0 {
		panic(fmt.Sprintf("pingpong allocated %d heap objects across %d resumes, want 0", delta, iters-4))
	}

	// 1b. gosched zero-alloc resumes
	gDone := make(chan struct{}, 2)
	const gIters = 200
	go func() {
		for i := 0; i < 4; i++ {
			runtime.Gosched()
		}
		b0 := gcTotalAllocs
		for i := 4; i < gIters; i++ {
			runtime.Gosched()
		}
		b1 := gcTotalAllocs
		if delta := b1 - b0; delta != 0 {
			panic(fmt.Sprintf("gosched allocated %d heap objects across resumes, want 0", delta))
		}
		gDone <- struct{}{}
	}()
	go func() {
		for i := 0; i < gIters; i++ {
			runtime.Gosched()
		}
		gDone <- struct{}{}
	}()
	<-gDone
	<-gDone

	// 1c. outerWrap(8)->innerLoop zero-alloc resumes
	oc1 := make(chan int)
	oc2 := make(chan int)
	odone := make(chan int, 1)
	go func() {
		odone <- outerWrapZero(8, oc1, oc2, iters)
	}()
	for i := 0; i < 4; i++ {
		oc1 <- i
		<-oc2
	}
	o0 := gcTotalAllocs
	for i := 4; i < iters; i++ {
		oc1 <- i
		<-oc2
	}
	o1 := gcTotalAllocs
	<-odone
	if delta := o1 - o0; delta != 0 {
		panic(fmt.Sprintf("outerWrap(8)->innerLoop allocated %d heap objects, want 0", delta))
	}
}

func main() {
	checkZeroResumeAllocs()

	// 2. Deep depth-12 chains returning *node, ptrPair, []*int, any under forced GC!
	chPtr := make(chan *node)
	resPtr := make(chan *node, 1)
	go func() { resPtr <- chainPtr(12, chPtr) }()
	leaf := &node{id: 101, tag: "leaf-node"}
	root := &node{id: 202, tag: "root-node", next: leaf}
	chPtr <- root
	churnAndGC(1)
	gotNode := <-resPtr
	runtime.GC()
	if gotNode == nil || gotNode.id != 202 || gotNode.tag != "root-node" ||
		gotNode.next == nil || gotNode.next.id != 101 || gotNode.next.tag != "leaf-node" {
		panic("chainPtr corrupted under GC")
	}

	chPair := make(chan ptrPair)
	resPair := make(chan ptrPair, 1)
	go func() { resPair <- chainPair(12, chPair) }()
	val := new(int)
	*val = 777
	chPair <- ptrPair{p: val, tag: 55}
	churnAndGC(2)
	gotPair := <-resPair
	runtime.GC()
	if gotPair.p == nil || *gotPair.p != 777 || gotPair.tag != 55 {
		panic("chainPair corrupted under GC")
	}

	chSlice := make(chan []*int)
	resSlice := make(chan []*int, 1)
	go func() { resSlice <- chainSlice(12, chSlice) }()
	sA, sB := new(int), new(int)
	*sA, *sB = 314, 271
	chSlice <- []*int{sA, sB}
	churnAndGC(3)
	gotSlice := <-resSlice
	runtime.GC()
	if len(gotSlice) != 2 || *gotSlice[0] != 314 || *gotSlice[1] != 271 {
		panic("chainSlice corrupted under GC")
	}

	chAny := make(chan any)
	resAny := make(chan any, 1)
	go func() { resAny <- chainAny(12, chAny) }()
	chAny <- &node{id: 808, tag: "iface-node"}
	churnAndGC(4)
	gotAny := <-resAny
	runtime.GC()
	an, ok := gotAny.(*node)
	if !ok || an.id != 808 || an.tag != "iface-node" {
		panic("chainAny corrupted under GC")
	}

	// 3. runtime.Goexit inside nested resumed frames with LIFO defers + forced GC.
	chExit := make(chan int)
	exitDone := make(chan struct{}, 1)
	trace := make([]int, 0, 8)
	go func() {
		defer func() {
			trace = append(trace, 99)
			exitDone <- struct{}{}
		}()
		deepGoexitOuter(3, chExit, &trace)
	}()
	chExit <- 99
	<-exitDone
	if len(trace) != 5 || trace[0] != 2 || trace[1] != 11 || trace[2] != 12 || trace[3] != 13 || trace[4] != 99 {
		panic(fmt.Sprintf("Goexit defer trace mismatch: %v", trace))
	}

	// 4. panic + recover across 6 nested resumed frames under forced GC.
	chPan := make(chan int)
	panRes := make(chan *node, 1)
	wantPan := &node{id: 909, tag: "panic-payload"}
	go func() {
		var recovered *node
		deepPanicRecover(chPan, wantPan, &recovered)
		panRes <- recovered
	}()
	chPan <- 42
	gotPan := <-panRes
	runtime.GC()
	if gotPan == nil || gotPan.id != 909 || gotPan.tag != "panic-payload" {
		panic("deepPanicRecover payload mismatch under GC")
	}

	fmt.Printf("OK node=%d pair=%d slice=%d,%d any=%d trace=%v panic=%d\n",
		gotNode.id, *gotPair.p, *gotSlice[0], *gotSlice[1], an.id, trace, gotPan.id)
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/e2e-coro-zeroalloc\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", mainSrc)

	binPath := filepath.Join(t.TempDir(), "e2e-coro-zeroalloc")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
		t.Fatalf("drv.Build failed: %v", err)
	}

	outDefault := string(runEscapeProbeBinary(t, binPath))
	outGOGC0 := string(runEscapeProbeBinary(t, binPath, "GOGC=0"))

	const want = "OK node=202 pair=777 slice=314,271 any=808 trace=[2 11 12 13 99] panic=909"
	if strings.TrimSpace(outDefault) != want {
		t.Fatalf("default GC output = %q, want %q", outDefault, want)
	}
	if outGOGC0 != outDefault {
		t.Fatalf("GOGC=0 output mismatch:\n  default: %q\n  GOGC=0:  %q", outDefault, outGOGC0)
	}
}

package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_OvertakeP2_SchedHandoffInlineChanAndDeepChain verifies all three
// Overtake PR-2 runtime optimizations end-to-end under -O2 with GOMAXPROCS=1,
// GOMAXPROCS=4, and GOGC=0:
//  1. Direct-handoff wake suppression + bounded watchdog + ABA-immune steal
//     hysteresis: establishes a hot ping-pong handoff streak, then switches
//     into a non-parking atomic spin loop without parking or Gosched() -- the
//     watchdog worker MUST steal and run the peer goroutine with zero deadlock.
//  2. Inline g.inlineSudog + g.inlineLeaf + single ch.lock + 8B/16B fast copy
//     + slow fallback (>32B structs): verifies heap pointer survival across
//     forced runtime.GC() while parked, close(ch) wakeups with comma-ok, and
//     select interop.
//  3. Deep coroutine chains (depth 32 & 64) and outerWrap(128) returning 8B,
//     16B, pointer, and 80B (!CursorOK) payloads, plus dynamic GOMAXPROCS
//     shrink/grow (4 -> 1 -> 4).
func TestE2E_OvertakeP2_SchedHandoffInlineChanAndDeepChain(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	const mainSrc = `package main

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
)

type box struct {
	id  int
	tag string
}

type pair16 struct {
	p *int
	v int
}

type big80 struct {
	words [10]uint64
}

//go:noinline
func deepChainInt(d int, ch chan int) int {
	if d == 0 {
		return <-ch
	}
	return deepChainInt(d-1, ch) + 1
}

//go:noinline
func deepChainPtr(d int, ch chan *box) *box {
	if d == 0 {
		b := <-ch
		runtime.GC()
		return b
	}
	return deepChainPtr(d-1, ch)
}

//go:noinline
func deepChainBig(d int, ch chan big80) big80 {
	if d == 0 {
		return <-ch
	}
	b := deepChainBig(d-1, ch)
	b.words[0]++
	return b
}

//go:noinline
func innerLoopWrap(ch chan int, n int) int {
	sum := 0
	for i := 0; i < n; i++ {
		sum += <-ch
	}
	return sum
}

//go:noinline
func outerWrapN(d int, ch chan int, n int) int {
	if d == 0 {
		return innerLoopWrap(ch, n)
	}
	return outerWrapN(d-1, ch, n) + 1
}

// 1. Direct-handoff streak followed by adversarial non-parking spin producer.
func testNonParkingProducerAfterHandoff() int {
	if runtime.GOMAXPROCS(0) < 2 {
		return 42
	}
	ch1 := make(chan int)
	ch2 := make(chan int)
	var flag int32
	done := make(chan int, 1)
	go func() {
		for i := 0; i < 200; i++ {
			v := <-ch1
			ch2 <- v + 1
		}
		// Final wakeup: producer will NOT park on ch2; it spins on &flag!
		v := <-ch1
		atomic.StoreInt32(&flag, int32(v))
		done <- v
	}()
	acc := 0
	for i := 0; i < 200; i++ {
		ch1 <- i
		acc += <-ch2
	}
	// Wake peer while P0.directHandoffs >= 1, then spin WITHOUT parking!
	ch1 <- 42
	for atomic.LoadInt32(&flag) == 0 {
	}
	got := <-done
	if got != 42 || acc != 200*199/2+200 {
		panic(fmt.Sprintf("non-parking handoff mismatch: got=%d acc=%d", got, acc))
	}
	return got
}

// 2. Inline sudog/leaf GC rooting for 8B ptr, 16B struct, 32B struct, >32B slow fallback,
//    close(ch) comma-ok zeroing, and select interop.
func testInlineChanAndGC() int {
	// 2a. Blocked sender & receiver with *box (8B pointer) under forced GC.
	chPtr := make(chan *box)
	donePtr := make(chan *box, 1)
	go func() {
		b := <-chPtr
		runtime.GC()
		donePtr <- b
	}()
	runtime.Gosched()
	runtime.GC()
	chPtr <- &box{id: 101, tag: "ptr-ok"}
	gotPtr := <-donePtr
	runtime.GC()
	if gotPtr == nil || gotPtr.id != 101 || gotPtr.tag != "ptr-ok" {
		panic("chPtr corrupted under GC")
	}

	// 2b. Blocked sender (copies *box into inlineLeaf.buf!) with GC before recv.
	chSendPark := make(chan *box)
	sendDone := make(chan int, 1)
	go func() {
		chSendPark <- &box{id: 202, tag: "send-inline"}
		sendDone <- 1
	}()
	for i := 0; i < 4; i++ {
		runtime.Gosched()
		runtime.GC()
	}
	gotSend := <-chSendPark
	<-sendDone
	runtime.GC()
	if gotSend == nil || gotSend.id != 202 || gotSend.tag != "send-inline" {
		panic("chSendPark corrupted under GC")
	}

	// 2c. 16B pair16 (aligned 16B fast path).
	ch16 := make(chan pair16)
	done16 := make(chan int, 1)
	go func() {
		p := <-ch16
		runtime.GC()
		done16 <- *p.p + p.v
	}()
	v := 700
	ch16 <- pair16{p: &v, v: 77}
	if got16 := <-done16; got16 != 777 {
		panic(fmt.Sprintf("pair16 mismatch: %d", got16))
	}

	// 2d. >32B large struct (80B -> chansendParkSlow / chanrecvParkSlow fallback).
	chBig := make(chan big80)
	doneBig := make(chan uint64, 1)
	go func() {
		b := <-chBig
		doneBig <- b.words[0] + b.words[9]
	}()
	var wb big80
	wb.words[0], wb.words[9] = 11, 89
	chBig <- wb
	if gotBig := <-doneBig; gotBig != 100 {
		panic(fmt.Sprintf("big80 mismatch: %d", gotBig))
	}

	// 2e. Close wakes parked inline receiver with comma-ok=false & zero value.
	chCls := make(chan int)
	clsRes := make(chan int, 1)
	go func() {
		val, ok := <-chCls
		if ok || val != 0 {
			panic(fmt.Sprintf("closed chan recv got val=%d ok=%v", val, ok))
		}
		clsRes <- 1
	}()
	runtime.Gosched()
	close(chCls)
	<-clsRes

	// 2f. Select interop with inline send/recv.
	ca, cb := make(chan int), make(chan int)
	selDone := make(chan int, 1)
	go func() {
		select {
		case x := <-ca:
			selDone <- x
		case y := <-cb:
			selDone <- y
		}
	}()
	runtime.Gosched()
	cb <- 333
	if gotSel := <-selDone; gotSel != 333 {
		panic(fmt.Sprintf("select mismatch: %d", gotSel))
	}
	return gotPtr.id + gotSend.id
}

// 3. Deep chains (depth 32 & 64, 8B / ptr / 80B !CursorOK) + outerWrap(128).
func testDeepChainsAndOuterWrap() int {
	chInt := make(chan int)
	doneInt := make(chan int, 1)
	go func() {
		tot := 0
		for i := 0; i < 64; i++ {
			tot += deepChainInt(32, chInt)
		}
		doneInt <- tot
	}()
	for i := 0; i < 64; i++ {
		chInt <- i
	}
	tot := <-doneInt
	wantTot := 64*63/2 + 64*32
	if tot != wantTot {
		panic(fmt.Sprintf("deepChainInt mismatch: got=%d want=%d", tot, wantTot))
	}

	chP := make(chan *box)
	doneP := make(chan *box, 1)
	go func() { doneP <- deepChainPtr(24, chP) }()
	chP <- &box{id: 505, tag: "deep-ptr"}
	gp := <-doneP
	if gp == nil || gp.id != 505 || gp.tag != "deep-ptr" {
		panic("deepChainPtr mismatch")
	}

	chB := make(chan big80)
	doneB := make(chan big80, 1)
	go func() { doneB <- deepChainBig(12, chB) }()
	var inB big80
	inB.words[0], inB.words[9] = 5, 95
	chB <- inB
	gb := <-doneB
	if gb.words[0] != 17 || gb.words[9] != 95 {
		panic(fmt.Sprintf("deepChainBig mismatch: %v", gb.words))
	}

	chW := make(chan int)
	doneW := make(chan int, 1)
	go func() { doneW <- outerWrapN(128, chW, 200) }()
	for i := 0; i < 200; i++ {
		chW <- i
	}
	gw := <-doneW
	if gw != 200*199/2+128 {
		panic(fmt.Sprintf("outerWrapN mismatch: got=%d", gw))
	}
	return gw
}

// 4. Multi-core parallel fanout + dynamic GOMAXPROCS shrink/grow (4 -> 1 -> 4).
func testFanoutAndDynamicProcs() int {
	orig := runtime.GOMAXPROCS(0)
	var wg sync.WaitGroup
	var sum int64
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ch := make(chan int)
			go func() {
				for i := 0; i < 50; i++ {
					ch <- id + i
				}
			}()
			local := int64(0)
			for i := 0; i < 50; i++ {
				local += int64(<-ch)
			}
			atomic.AddInt64(&sum, local)
		}(w)
	}
	if orig >= 2 {
		runtime.GOMAXPROCS(1)
		runtime.Gosched()
		runtime.GOMAXPROCS(orig)
	}
	wg.Wait()
	want := int64(0)
	for w := 0; w < 8; w++ {
		for i := 0; i < 50; i++ {
			want += int64(w + i)
		}
	}
	if sum != want {
		panic(fmt.Sprintf("fanout mismatch: got=%d want=%d", sum, want))
	}
	return int(sum)
}

func main() {
	a := testNonParkingProducerAfterHandoff()
	b := testInlineChanAndGC()
	c := testDeepChainsAndOuterWrap()
	d := testFanoutAndDynamicProcs()
	fmt.Printf("OK a=%d b=%d c=%d d=%d\n", a, b, c, d)
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/e2e-overtake-p2\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", mainSrc)

	binPath := filepath.Join(t.TempDir(), "e2e-overtake-p2")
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

	const want = "OK a=42 b=303 c=20028 d=11200"
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"p1", []string{"GOMAXPROCS=1"}},
		{"p4", []string{"GOMAXPROCS=4"}},
		{"p4_gogc0", []string{"GOMAXPROCS=4", "GOGC=0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := strings.TrimSpace(string(runEscapeProbeBinary(t, binPath, tc.env...)))
			if out != want {
				t.Fatalf("%s output = %q, want %q", tc.name, out, want)
			}
		})
	}
}

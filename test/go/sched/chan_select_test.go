package sched_test

import (
	"math"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Select fairness, stack-adjustment, and write-barrier channel tests ported
// from GOROOT/src/runtime/chan_test.go and chanbarrier_test.go.

func TestSelectFairness(t *testing.T) {
	const trials = 10000
	c1 := make(chan byte, trials+1)
	c2 := make(chan byte, trials+1)
	for range trials + 1 {
		c1 <- 1
		c2 <- 2
	}
	c3 := make(chan byte)
	c4 := make(chan byte)
	out := make(chan byte)
	done := make(chan byte)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			var b byte
			select {
			case b = <-c3:
			case b = <-c4:
			case b = <-c1:
			case b = <-c2:
			}
			select {
			case out <- b:
			case <-done:
				return
			}
		}
	}()
	cnt1, cnt2 := 0, 0
	for range trials {
		switch b := <-out; b {
		case 1:
			cnt1++
		case 2:
			cnt2++
		default:
			t.Fatalf("unexpected value %d on channel", b)
		}
	}
	const mean = trials * 0.5
	const variance = trials * 0.5 * (1 - 0.5)
	stddev := math.Sqrt(variance)
	if math.Abs(float64(cnt1-mean)) > 10*stddev {
		t.Errorf("unfair select: in %d trials, results were %d, %d", trials, cnt1, cnt2)
	}
	close(done)
	wg.Wait()
}

func TestChanSendInterface(t *testing.T) {
	type mt struct{}
	m := &mt{}
	c := make(chan any, 1)
	c <- m
	select {
	case c <- m:
	default:
	}
	select {
	case c <- m:
	case c <- &mt{}:
	default:
	}
}

func TestPseudoRandomSend(t *testing.T) {
	const n = 100
	for _, chanCap := range []int{0, n} {
		c := make(chan int, chanCap)
		l := make([]int, n)
		var m sync.Mutex
		m.Lock()
		go func() {
			for i := range n {
				runtime.Gosched()
				l[i] = <-c
			}
			m.Unlock()
		}()
		for range n {
			select {
			case c <- 1:
			case c <- 0:
			}
		}
		m.Lock()
		n0, n1 := 0, 0
		for _, v := range l {
			n0 += (v + 1) % 2
			n1 += v
		}
		if n0 <= n/10 || n1 <= n/10 {
			t.Errorf("want pseudorandom, got %d zeros and %d ones (chan cap %d)", n0, n1, chanCap)
		}
	}
}

func TestMultiConsumer(t *testing.T) {
	const nwork = 16
	const niter = 50000
	pn := []int{2, 3, 7, 11, 13, 17, 19, 23, 27, 31}

	q := make(chan int, nwork*3)
	r := make(chan int, nwork*3)
	var wg sync.WaitGroup
	for i := range nwork {
		wg.Add(1)
		go func(w int) {
			for v := range q {
				if pn[w%len(pn)] == v {
					runtime.Gosched()
				}
				r <- v
			}
			wg.Done()
		}(i)
	}

	expect := 0
	go func() {
		for i := range niter {
			v := pn[i%len(pn)]
			expect += v
			q <- v
		}
		close(q)
		wg.Wait()
		close(r)
	}()

	n, s := 0, 0
	for v := range r {
		n++
		s += v
	}
	if n != niter || s != expect {
		t.Errorf("expected sum %d (got %d) from %d iter (saw %d)", expect, s, niter, n)
	}
}

func TestShrinkStackDuringBlockedSend(t *testing.T) {
	const n = 10
	c := make(chan int)
	done := make(chan struct{})
	go func() {
		for i := range n {
			c <- i
			stackGrowthRecursive(20)
		}
		done <- struct{}{}
	}()
	for i := range n {
		x := <-c
		if x != i {
			t.Errorf("bad channel read: want %d, got %d", i, x)
		}
		time.Sleep(time.Millisecond)
		runtime.GC()
	}
	<-done
}

func TestNoShrinkStackWhileParking(t *testing.T) {
	const n = 10
	send := func(c chan<- int, done chan struct{}) {
		for i := range n {
			c <- i
			stackGrowthRecursive(20)
		}
		done <- struct{}{}
	}
	recv := func(c <-chan int, done chan struct{}) {
		for range n {
			time.Sleep(10 * time.Microsecond)
			<-c
		}
		done <- struct{}{}
	}
	for range 40 {
		c := make(chan int)
		done := make(chan struct{})
		go recv(c, done)
		go send(c, done)
		time.Sleep(50 * time.Microsecond)
		runtime.GC()
		<-done
		<-done
	}
}

func TestSelectDuplicateChannel(t *testing.T) {
	c := make(chan int)
	d := make(chan int)
	e := make(chan int)
	bDone := make(chan int, 1)

	go func() {
		select {
		case <-c:
		case <-c:
		case <-d:
		}
		e <- 9
	}()
	time.Sleep(time.Millisecond)

	go func() {
		bDone <- <-c
	}()
	time.Sleep(time.Millisecond)

	d <- 7
	<-e
	c <- 8
	if got := <-bDone; got != 8 {
		t.Fatalf("goroutine B got %d, want 8", got)
	}
}

func TestSelectStackAdjust(t *testing.T) {
	c := make(chan *int)
	d := make(chan *int)
	ready1 := make(chan bool)
	ready2 := make(chan bool)

	f := func(ready chan bool, dup bool) {
		stackGrowthRecursive((10 << 10) / (128 * 8))
		ready <- true

		val := 42
		cx := &val

		var c2, d2 chan *int
		if dup {
			c2 = c
			d2 = d
		}
		select {
		case cx = <-c:
		case <-c2:
		case <-d:
		case <-d2:
		}
		if cx != &val {
			t.Error("cx no longer points to val")
		} else if val != 42 {
			t.Error("val changed")
		} else {
			*cx = 43
			if val != 43 {
				t.Error("changing *cx failed to change val")
			}
		}
		ready <- true
	}

	go f(ready1, false)
	go f(ready2, true)
	<-ready1
	<-ready2
	time.Sleep(10 * time.Millisecond)
	runtime.GC()
	close(d)
	<-ready1
	<-ready2
}

type chanBarrierResp struct{}
type chanBarrierErr struct{}

func (chanBarrierErr) Error() string { return "" }

func doChanBarrierReq(useSelect bool) (*chanBarrierResp, error) {
	type async struct {
		resp *chanBarrierResp
		err  error
	}
	ch := make(chan *async)
	done := make(chan struct{})
	if useSelect {
		go func() {
			select {
			case ch <- &async{resp: nil, err: chanBarrierErr{}}:
			case <-done:
			}
		}()
	} else {
		go func() {
			ch <- &async{resp: nil, err: chanBarrierErr{}}
		}()
	}
	r := <-ch
	runtime.Gosched()
	return r.resp, r.err
}

//go:noinline
func makeBarrierBytes() []byte {
	return make([]byte, 1<<10)
}

func testChanSendBarrier(t *testing.T, useSelect bool) {
	var wg sync.WaitGroup
	const outer = 8
	inner := 400
	if testing.Short() {
		inner = 100
	}
	for range outer {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var garbage []byte
			for range inner {
				_, err := doChanBarrierReq(useSelect)
				if _, ok := err.(chanBarrierErr); !ok {
					t.Errorf("corrupted channel error value: %T", err)
					return
				}
				garbage = makeBarrierBytes()
			}
			runtime.KeepAlive(garbage)
		}()
	}
	wg.Wait()
}

func TestChanSendSelectBarrier(t *testing.T) {
	testChanSendBarrier(t, true)
}

func TestChanSendBarrier(t *testing.T) {
	testChanSendBarrier(t, false)
}

package sched_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Core channel/select race and stress tests ported from
// GOROOT/src/runtime/chan_test.go.

func TestChan(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	const N = 20
	for chanCap := range N {
		{
			c := make(chan int, chanCap)
			var recv1, recv2 atomic.Bool
			go func() {
				_ = <-c
				recv1.Store(true)
			}()
			go func() {
				_, _ = <-c
				recv2.Store(true)
			}()
			time.Sleep(time.Millisecond)
			if recv1.Load() || recv2.Load() {
				t.Fatalf("chan[%d]: receive from empty chan", chanCap)
			}
			select {
			case _ = <-c:
				t.Fatalf("chan[%d]: receive from empty chan", chanCap)
			default:
			}
			select {
			case _, _ = <-c:
				t.Fatalf("chan[%d]: receive from empty chan", chanCap)
			default:
			}
			c <- 0
			c <- 0
		}

		{
			c := make(chan int, chanCap)
			for i := range chanCap {
				c <- i
			}
			sent := uint32(0)
			done := make(chan struct{})
			go func() {
				c <- 0
				atomic.StoreUint32(&sent, 1)
				close(done)
			}()
			time.Sleep(time.Millisecond)
			if atomic.LoadUint32(&sent) != 0 {
				t.Fatalf("chan[%d]: send to full chan", chanCap)
			}
			select {
			case c <- 0:
				t.Fatalf("chan[%d]: send to full chan", chanCap)
			default:
			}
			<-c
			<-done
		}

		{
			c := make(chan int, chanCap)
			for i := range chanCap {
				c <- i
			}
			close(c)
			for i := range chanCap {
				v := <-c
				if v != i {
					t.Fatalf("chan[%d]: received %v, expected %v", chanCap, v, i)
				}
			}
			if v := <-c; v != 0 {
				t.Fatalf("chan[%d]: received %v, expected %v", chanCap, v, 0)
			}
			if v, ok := <-c; v != 0 || ok {
				t.Fatalf("chan[%d]: received %v/%v, expected %v/%v", chanCap, v, ok, 0, false)
			}
		}

		{
			c := make(chan int, chanCap)
			done := make(chan bool)
			go func() {
				v, ok := <-c
				done <- v == 0 && !ok
			}()
			time.Sleep(time.Millisecond)
			close(c)
			if !<-done {
				t.Fatalf("chan[%d]: received non zero from closed chan", chanCap)
			}
		}

		{
			c := make(chan int, chanCap)
			go func() {
				for i := range 100 {
					c <- i
				}
			}()
			for i := range 100 {
				v := <-c
				if v != i {
					t.Fatalf("chan[%d]: received %v, expected %v", chanCap, v, i)
				}
			}

			go func() {
				for i := range 100 {
					c <- i
				}
			}()
			for i := range 100 {
				v, ok := <-c
				if !ok || v != i {
					t.Fatalf("chan[%d]: receive failed, got %v/%v want %v/true", chanCap, v, ok, i)
				}
			}

			const P = 4
			const L = 400
			var sendWG sync.WaitGroup
			for range P {
				sendWG.Add(1)
				go func() {
					defer sendWG.Done()
					for i := range L {
						c <- i
					}
				}()
			}
			done := make(chan map[int]int, P)
			for range P {
				go func() {
					recv := make(map[int]int, L)
					for range L {
						v := <-c
						recv[v]++
					}
					done <- recv
				}()
			}
			recv := make(map[int]int, L)
			for range P {
				for k, v := range <-done {
					recv[k] += v
				}
			}
			sendWG.Wait()
			if len(recv) != L {
				t.Fatalf("chan[%d]: received %v distinct values, expected %v", chanCap, len(recv), L)
			}
			for _, v := range recv {
				if v != P {
					t.Fatalf("chan[%d]: received count %v, expected %v", chanCap, v, P)
				}
			}
		}

		{
			c := make(chan int, chanCap)
			if len(c) != 0 || cap(c) != chanCap {
				t.Fatalf("chan[%d]: bad len/cap, expect %v/%v, got %v/%v", chanCap, 0, chanCap, len(c), cap(c))
			}
			for i := range chanCap {
				c <- i
			}
			if len(c) != chanCap || cap(c) != chanCap {
				t.Fatalf("chan[%d]: bad len/cap, expect %v/%v, got %v/%v", chanCap, chanCap, chanCap, len(c), cap(c))
			}
		}
	}
}

func TestNonblockRecvRace(t *testing.T) {
	n := 2000
	if testing.Short() {
		n = 100
	}
	for range n {
		c := make(chan int, 1)
		c <- 1
		done := make(chan bool, 1)
		go func() {
			select {
			case <-c:
				done <- true
			default:
				done <- false
			}
		}()
		close(c)
		<-c
		if !<-done {
			t.Fatal("chan is not ready")
		}
	}
}

func TestNonblockSelectRace(t *testing.T) {
	n := 5000
	if testing.Short() {
		n = 1000
	}
	done := make(chan bool, 1)
	for range n {
		c1 := make(chan int, 1)
		c2 := make(chan int, 1)
		c1 <- 1
		go func() {
			select {
			case <-c1:
			case <-c2:
			default:
				done <- false
				return
			}
			done <- true
		}()
		c2 <- 1
		select {
		case <-c1:
		default:
		}
		if !<-done {
			t.Fatal("no chan is ready")
		}
	}
}

func TestNonblockSelectRace2(t *testing.T) {
	n := 5000
	if testing.Short() {
		n = 1000
	}
	done := make(chan bool, 1)
	for range n {
		c1 := make(chan int, 1)
		c2 := make(chan int)
		c1 <- 1
		go func() {
			select {
			case <-c1:
			case <-c2:
			default:
				done <- false
				return
			}
			done <- true
		}()
		close(c2)
		select {
		case <-c1:
		default:
		}
		if !<-done {
			t.Fatal("no chan is ready")
		}
	}
}

func TestSelfSelect(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	for _, chanCap := range []int{0, 10} {
		var wg sync.WaitGroup
		wg.Add(2)
		c := make(chan int, chanCap)
		for p := range 2 {
			go func(p int) {
				defer wg.Done()
				for i := range 1000 {
					if p == 0 || i%2 == 0 {
						select {
						case c <- p:
						case v := <-c:
							if chanCap == 0 && v == p {
								t.Errorf("self receive")
								return
							}
						}
					} else {
						select {
						case v := <-c:
							if chanCap == 0 && v == p {
								t.Errorf("self receive")
								return
							}
						case c <- p:
						}
					}
				}
			}(p)
		}
		wg.Wait()
	}
}

func TestSelectStress(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(8))
	var c [4]chan int
	c[0] = make(chan int)
	c[1] = make(chan int)
	c[2] = make(chan int, 2)
	c[3] = make(chan int, 3)
	N := 10000
	if testing.Short() {
		N = 2000
	}
	var wg sync.WaitGroup
	wg.Add(10)
	for k := range 4 {
		go func(k int) {
			for range N {
				c[k] <- 0
			}
			wg.Done()
		}(k)
		go func(k int) {
			for range N {
				<-c[k]
			}
			wg.Done()
		}(k)
	}
	go func() {
		var n [4]int
		c1 := c
		for range 4 * N {
			select {
			case c1[3] <- 0:
				n[3]++
				if n[3] == N {
					c1[3] = nil
				}
			case c1[2] <- 0:
				n[2]++
				if n[2] == N {
					c1[2] = nil
				}
			case c1[0] <- 0:
				n[0]++
				if n[0] == N {
					c1[0] = nil
				}
			case c1[1] <- 0:
				n[1]++
				if n[1] == N {
					c1[1] = nil
				}
			}
		}
		wg.Done()
	}()
	go func() {
		var n [4]int
		c1 := c
		for range 4 * N {
			select {
			case <-c1[0]:
				n[0]++
				if n[0] == N {
					c1[0] = nil
				}
			case <-c1[1]:
				n[1]++
				if n[1] == N {
					c1[1] = nil
				}
			case <-c1[2]:
				n[2]++
				if n[2] == N {
					c1[2] = nil
				}
			case <-c1[3]:
				n[3]++
				if n[3] == N {
					c1[3] = nil
				}
			}
		}
		wg.Done()
	}()
	wg.Wait()
}

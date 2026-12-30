package sched_test

import (
	"fmt"
	"net"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	registerSubproc("NumGoroutine", subprocNumGoroutine)
	registerSubproc("BigGOMAXPROCS", subprocBigGOMAXPROCS)
}

func subprocNumGoroutine() {
	fmt.Println(runtime.NumGoroutine())
}

func subprocBigGOMAXPROCS() {
	const workers = 16
	done := make(chan int, workers)
	for i := range workers {
		go func(id int) {
			runtime.Gosched()
			done <- id
		}(i)
	}
	sum := 0
	for range workers {
		sum += <-done
	}
	if sum != workers*(workers-1)/2 {
		fmt.Printf("bad sum: %d\n", sum)
		return
	}
	fmt.Println("OK")
}

func TestStopTheWorldDeadlock(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}
	maxprocs := runtime.GOMAXPROCS(3)
	defer runtime.GOMAXPROCS(maxprocs)

	iters := 250
	if testing.Short() {
		iters = 50
	}

	stop := make(chan struct{})
	var pmDone sync.WaitGroup
	pmDone.Add(1)
	var perpetuumMobile func()
	perpetuumMobile = func() {
		select {
		case <-stop:
			pmDone.Done()
		default:
			go perpetuumMobile()
		}
	}

	compl := make(chan bool, 2)
	go func() {
		for range iters {
			runtime.GC()
		}
		compl <- true
	}()
	go func() {
		for range iters {
			runtime.GOMAXPROCS(3)
		}
		compl <- true
	}()
	go perpetuumMobile()

	<-compl
	<-compl
	close(stop)
	waitWGTimeout(t, &pmDone, 5*time.Second, "perpetuumMobile shutdown")
}

func TestYieldProgress(t *testing.T) {
	testYieldProgress(t, false)
}

func TestYieldLockedProgress(t *testing.T) {
	testYieldProgress(t, true)
}

func testYieldProgress(t *testing.T, locked bool) {
	t.Helper()
	c := make(chan bool)
	cack := make(chan bool)
	go func() {
		if locked {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		for {
			select {
			case <-c:
				cack <- true
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	time.Sleep(10 * time.Millisecond)
	c <- true
	<-cack
}

func TestYieldLocked(t *testing.T) {
	const N = 10
	c := make(chan bool)
	go func() {
		runtime.LockOSThread()
		for range N {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
		c <- true
		// runtime.UnlockOSThread() is deliberately omitted.
	}()
	<-c
}

func TestGoroutineParallelism(t *testing.T) {
	if runtime.NumCPU() == 1 {
		t.Skip("skipping on uniprocessor")
	}
	P := 4
	N := 8
	if testing.Short() {
		P = 3
		N = 3
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(P))
	// Disable GC so spinning goroutines cannot deadlock waiting on STW.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.GC()

	for range N {
		done := make(chan bool)
		x := uint32(0)
		for p := range P {
			go func(p int) {
				for i := range 3 {
					expected := uint32(P*i + p)
					for atomic.LoadUint32(&x) != expected {
					}
					atomic.StoreUint32(&x, expected+1)
				}
				done <- true
			}(p)
		}
		for range P {
			<-done
		}
	}
}

func TestGoroutineParallelism2(t *testing.T) {
	testGoroutineParallelism2(t, true, false)
	testGoroutineParallelism2(t, false, true)
	testGoroutineParallelism2(t, true, true)
}

func testGoroutineParallelism2(t *testing.T, load, netpoll bool) {
	if runtime.NumCPU() == 1 {
		t.Skip("skipping on uniprocessor")
	}
	P := 4
	N := 6
	if testing.Short() {
		N = 3
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(P))
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.GC()

	for range N {
		if load {
			done := make(chan bool)
			x := uint32(0)
			for range P {
				go func() {
					if atomic.AddUint32(&x, 1) == uint32(P) {
						done <- true
						return
					}
					for atomic.LoadUint32(&x) != uint32(P) {
					}
				}()
			}
			<-done
		}
		if netpoll {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				defer ln.Close()
			}
		}
		done := make(chan bool)
		x := uint32(0)
		for p := range P / 2 {
			go func(p int) {
				for sub := range 2 {
					go func(sub int) {
						for i := range 3 {
							expected := uint32(P*i + p*2 + sub)
							for atomic.LoadUint32(&x) != expected {
							}
							atomic.StoreUint32(&x, expected+1)
						}
						done <- true
					}(sub)
				}
			}(p)
		}
		for range P {
			<-done
		}
	}
}

func TestBlockLocked(t *testing.T) {
	const N = 10
	c := make(chan bool)
	go func() {
		runtime.LockOSThread()
		for range N {
			c <- true
		}
		runtime.UnlockOSThread()
	}()
	for range N {
		<-c
	}
}

func TestNumGoroutine(t *testing.T) {
	out, err := runSubproc(t, "NumGoroutine", 5*time.Second)
	if err != nil {
		t.Fatalf("NumGoroutine subprocess failed: %v\noutput:\n%s", err, out)
	}
	want := "1\n"
	if out != want {
		t.Fatalf("want %q, got %q", want, out)
	}

	buf := make([]byte, 1<<20)
	for i := 0; ; i++ {
		runtime.Gosched()
		n := runtime.NumGoroutine()
		snap := buf[:runtime.Stack(buf, true)]

		// Exclude "created by ... in goroutine N" lines so only goroutine headers count.
		cleaned := strings.ReplaceAll(string(snap), "in goroutine", "")
		nstk := strings.Count(cleaned, "goroutine ")
		if n == nstk {
			break
		}
		if i >= 10 {
			t.Fatalf("NumGoroutine=%d, but found %d goroutines in stack dump:\n%s", n, nstk, snap)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestBigGOMAXPROCS(t *testing.T) {
	out, err := runSubproc(t, "BigGOMAXPROCS", 10*time.Second, "GOMAXPROCS=1024")
	for _, errstr := range []string{
		"failed to create new OS thread",
		"cannot allocate memory",
	} {
		if strings.Contains(out, errstr) {
			t.Skipf("failed to create threads under GOMAXPROCS=1024")
		}
	}
	if err != nil {
		t.Fatalf("BigGOMAXPROCS failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

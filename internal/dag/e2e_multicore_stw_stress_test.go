package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_Multicore_STWMutexNetpollAndTimerStress compiles and executes a real
// multi-core (GOMAXPROCS=4) workload combining:
//  1. Concurrent bidirectional OS-pipe netpoll client/server I/O (rtPollOpen /
//     rtPollWait / rtPollReady / rtPollSetDeadline / rtPollClose + coroPoolAlloc
//     / coroFreeFrame / cframePoolLookupSize) with continuous back-to-back
//     runtime.GC() STW cycles and channel/select/mutex traffic, directly
//     stressing the exact tcp_http_4x100 STW/mutex deadlock pattern without
//     requiring loopback TCP sockets in restricted sandboxes.
//  2. Multi-M timer ordering, Stop, and Reset stress across repeated rounds
//     under active worker Ms and concurrent GC cycles.
func TestE2E_Multicore_STWMutexNetpollAndTimerStress(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/stwmutexstress\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func nonblockPipe() (*os.File, *os.File, error) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		return nil, nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	if err := syscall.SetNonblock(fds[0], true); err != nil {
		syscall.Close(fds[0])
		syscall.Close(fds[1])
		return nil, nil, err
	}
	if err := syscall.SetNonblock(fds[1], true); err != nil {
		syscall.Close(fds[0])
		syscall.Close(fds[1])
		return nil, nil, err
	}
	return os.NewFile(uintptr(fds[0]), "|0"), os.NewFile(uintptr(fds[1]), "|1"), nil
}

func runPipeNetpollAndSTWGCStorm() int64 {
	const pairs = 4
	const reqsPerPair = 80

	var stopGC atomic.Bool
	var gcCycles atomic.Int64
	var gcWG sync.WaitGroup

	// Two aggressive STW GC + allocation storm goroutines running back-to-back
	// while non-blocking OS-pipe netpoll + cframe pool + channels hammer
	// runtime mutexes and STW Dekker handshakes.
	for g := 0; g < 2; g++ {
		gcWG.Add(1)
		id := g
		go func() {
			defer gcWG.Done()
			for !stopGC.Load() {
				b := make([]byte, 256)
				b[0] = byte(id)
				runtime.GC()
				gcCycles.Add(1)
				time.Sleep(100 * time.Microsecond)
			}
		}()
	}

	// Concurrent channel/select/cframe churn goroutines contending on
	// rtCFramePoolLock and ch.lock simultaneously with rtPollWait.
	var churnWG sync.WaitGroup
	for k := 0; k < 2; k++ {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			c1 := make(chan int)
			c2 := make(chan int)
			for i := 0; i < 160; i++ {
				v := i + 1
				go func() {
					if v%2 == 0 {
						c1 <- v
					} else {
						c2 <- v
					}
				}()
				select {
				case got := <-c1:
					if got != v {
						panic("c1 mismatch")
					}
				case got := <-c2:
					if got != v {
						panic("c2 mismatch")
					}
				}
			}
		}()
	}

	var ioWG sync.WaitGroup
	var totalBytes atomic.Int64
	for p := 0; p < pairs; p++ {
		c2sR, c2sW, err := nonblockPipe()
		if err != nil {
			panic(fmt.Sprintf("nonblockPipe c2s: %v", err))
		}
		s2cR, s2cW, err := nonblockPipe()
		if err != nil {
			panic(fmt.Sprintf("nonblockPipe s2c: %v", err))
		}
		// SetReadDeadline verifies the OS pipes are registered with netpoll
		// (internal/poll -> runtime.rtPollOpen / rtPollSetDeadline / rtPollWait).
		if derr := c2sR.SetReadDeadline(time.Now().Add(15 * time.Second)); derr != nil {
			panic(fmt.Sprintf("c2sR SetReadDeadline (netpoll inactive?): %v", derr))
		}
		if derr := s2cR.SetReadDeadline(time.Now().Add(15 * time.Second)); derr != nil {
			panic(fmt.Sprintf("s2cR SetReadDeadline (netpoll inactive?): %v", derr))
		}

		// Echo server goroutine parked in rtPollWait on c2sR.
		ioWG.Add(1)
		go func(r, w *os.File) {
			defer ioWG.Done()
			defer r.Close()
			defer w.Close()
			var buf [16]byte
			for {
				if _, rerr := io.ReadFull(r, buf[:]); rerr != nil {
					return
				}
				for j := range buf {
					buf[j] ^= 0x5A
				}
				if _, werr := w.Write(buf[:]); werr != nil {
					return
				}
			}
		}(c2sR, s2cW)

		// Client goroutine writing to c2sW and parking in rtPollWait on s2cR.
		ioWG.Add(1)
		id := p
		go func(r, w *os.File) {
			defer ioWG.Done()
			defer r.Close()
			defer w.Close()
			var req, resp [16]byte
			for round := 0; round < reqsPerPair; round++ {
				for j := range req {
					req[j] = byte(id*31 + round + j)
				}
				if _, werr := w.Write(req[:]); werr != nil {
					panic(fmt.Sprintf("client write: %v", werr))
				}
				if _, rerr := io.ReadFull(r, resp[:]); rerr != nil {
					panic(fmt.Sprintf("client read: %v", rerr))
				}
				for j := range resp {
					if resp[j] != (req[j] ^ 0x5A) {
						panic("echo payload mismatch")
					}
				}
				totalBytes.Add(int64(len(resp)))
			}
		}(s2cR, c2sW)
	}

	ioWG.Wait()
	churnWG.Wait()
	stopGC.Store(true)
	gcWG.Wait()

	if gcCycles.Load() == 0 {
		panic("expected >= 1 GC cycle during netpoll storm")
	}
	return totalBytes.Load()
}

func runMultiMTimerOrderingStress() int {
	// Verify multi-M timer firing, Stop, Reset, and AfterFunc completion while
	// 4 OS threads are active and GC runs concurrently.
	const rounds = 6
	total := 0
	for r := 0; r < rounds; r++ {
		var mu sync.Mutex
		var order []int
		done := make(chan struct{}, 3)
		record := func(id int) {
			mu.Lock()
			order = append(order, id)
			mu.Unlock()
			done <- struct{}{}
		}

		t3 := time.AfterFunc(45*time.Millisecond, func() { record(3) })
		t1 := time.AfterFunc(15*time.Millisecond, func() { record(1) })
		tStop := time.AfterFunc(500*time.Millisecond, func() { record(99) })
		t2 := time.AfterFunc(500*time.Millisecond, func() { record(2) })
		if !tStop.Stop() {
			panic("expected active timer Stop to return true")
		}
		if tStop.Stop() {
			panic("expected second Stop to return false")
		}
		if !t2.Reset(30 * time.Millisecond) {
			panic("expected active timer Reset to return true")
		}
		runtime.GC()

		for i := 0; i < 3; i++ {
			<-done
		}
		_ = t1
		_ = t3
		if len(order) != 3 || order[0] != 1 || order[1] != 2 || order[2] != 3 {
			panic(fmt.Sprintf("round %d timer order mismatch: %v", r, order))
		}
		total += len(order)
	}
	return total
}

func main() {
	if runtime.GOMAXPROCS(0) != 4 {
		panic(fmt.Sprintf("expected GOMAXPROCS=4, got %d", runtime.GOMAXPROCS(0)))
	}
	bytes := runPipeNetpollAndSTWGCStorm()
	timers := runMultiMTimerOrderingStress()
	fmt.Printf("PASS stw_mutex_netpoll_timer bytes=%d timers=%d\n", bytes, timers)
}
`)

	binPath := filepath.Join(t.TempDir(), "stwmutexstress")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build stwmutexstress: %v", err)
	}

	const want = "PASS stw_mutex_netpoll_timer bytes=5120 timers=18"
	for run := 0; run < 3; run++ {
		got := strings.TrimSpace(string(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=4")))
		if got != want {
			t.Fatalf("run %d output mismatch:\ngot:  %q\nwant: %q", run, got, want)
		}
	}
}

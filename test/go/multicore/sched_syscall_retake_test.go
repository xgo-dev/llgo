package multicore

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitWGTimeout(t *testing.T, wg *sync.WaitGroup, timeout time.Duration, label string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("timed out after %v waiting for %s", timeout, label)
	}
}

func runBlockingIOForwardProgress(t *testing.T, procs int) {
	t.Helper()
	origProcs := runtime.GOMAXPROCS(procs)
	defer runtime.GOMAXPROCS(origProcs)

	pipeCount := procs + 2
	tcpCount := procs + 1
	sleepCount := 2

	type pipePair struct {
		r *os.File
		w *os.File
	}
	pipes := make([]pipePair, pipeCount)
	for i := range pipes {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe(%d): %v", i, err)
		}
		pipes[i] = pipePair{r: r, w: w}
		defer r.Close()
		defer w.Close()
	}

	listeners := make([]net.Listener, tcpCount)
	for i := range listeners {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen(%d): %v", i, err)
		}
		listeners[i] = ln
		defer ln.Close()
	}

	var entered atomic.Int32
	var blockedWG sync.WaitGroup
	var ioErr atomic.Pointer[string]
	recordErr := func(msg string) {
		s := msg
		ioErr.CompareAndSwap(nil, &s)
	}

	// Launch K > P goroutines that block in pipe Read, TCP Accept, and time.Sleep.
	for i := range pipes {
		blockedWG.Add(1)
		idx := i
		go func() {
			defer blockedWG.Done()
			entered.Add(1)
			var buf [8]byte
			if _, err := io.ReadFull(pipes[idx].r, buf[:]); err != nil {
				recordErr(fmt.Sprintf("pipe %d read: %v", idx, err))
				return
			}
			want := [8]byte{byte(idx + 1), 0xA5, 0x5A, byte(idx ^ 0x3C), 1, 2, 3, 4}
			if buf != want {
				recordErr(fmt.Sprintf("pipe %d payload mismatch: got %x want %x", idx, buf, want))
			}
		}()
	}

	for i := range listeners {
		blockedWG.Add(1)
		idx := i
		go func() {
			defer blockedWG.Done()
			entered.Add(1)
			conn, err := listeners[idx].Accept()
			if err != nil {
				recordErr(fmt.Sprintf("tcp accept %d: %v", idx, err))
				return
			}
			defer conn.Close()
			var buf [8]byte
			if _, err := io.ReadFull(conn, buf[:]); err != nil {
				recordErr(fmt.Sprintf("tcp read %d: %v", idx, err))
				return
			}
			if buf[0] != byte(idx+10) || buf[7] != 0xEE {
				recordErr(fmt.Sprintf("tcp %d payload mismatch: got %x", idx, buf))
			}
		}()
	}

	for range sleepCount {
		blockedWG.Add(1)
		go func() {
			defer blockedWG.Done()
			entered.Add(1)
			time.Sleep(25 * time.Millisecond)
		}()
	}

	totalBlocked := int32(pipeCount + tcpCount + sleepCount)
	waitDeadline := time.Now().Add(5 * time.Second)
	for entered.Load() < totalBlocked {
		if time.Now().After(waitDeadline) {
			t.Fatalf("blocked I/O goroutines failed to start: entered=%d want=%d", entered.Load(), totalBlocked)
		}
		runtime.Gosched()
	}
	for range 8 {
		runtime.Gosched()
	}

	// While all I/O waiters remain blocked, CPU and channel goroutines MUST
	// continue making forward progress and finish before unblocking any I/O.
	cpuDone := make(chan int64, 1)
	go func() {
		workers := procs + 2
		const rounds = 80
		var wg sync.WaitGroup
		var total atomic.Int64
		for w := range workers {
			wg.Add(1)
			id := w
			go func() {
				defer wg.Done()
				ping := make(chan int)
				pong := make(chan int)
				go func() {
					for range rounds {
						v := <-ping
						pong <- v + 1
					}
				}()
				var local int64
				for r := 1; r <= rounds; r++ {
					ping <- r + id
					local += int64(<-pong)
				}
				total.Add(local)
			}()
		}
		wg.Wait()
		cpuDone <- total.Load()
	}()

	cpuTimer := time.NewTimer(5 * time.Second)
	defer cpuTimer.Stop()
	var gotTotal int64
	select {
	case gotTotal = <-cpuDone:
	case <-cpuTimer.C:
		t.Fatalf("GOMAXPROCS=%d: CPU/channel workers starved while %d I/O goroutines were blocked", procs, totalBlocked)
	}
	workers := procs + 2
	const rounds = 80
	var wantTotal int64
	for w := range workers {
		for r := 1; r <= rounds; r++ {
			wantTotal += int64(r + w + 1)
		}
	}
	if gotTotal != wantTotal {
		t.Fatalf("GOMAXPROCS=%d: CPU/channel checksum=%d, want %d", procs, gotTotal, wantTotal)
	}

	// Now unblock every pipe and TCP waiter and assert clean completion.
	for i := range pipes {
		msg := [8]byte{byte(i + 1), 0xA5, 0x5A, byte(i ^ 0x3C), 1, 2, 3, 4}
		if _, err := pipes[i].w.Write(msg[:]); err != nil {
			t.Fatalf("pipe %d write: %v", i, err)
		}
	}
	for i := range listeners {
		conn, err := net.DialTimeout("tcp", listeners[i].Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatalf("tcp dial %d: %v", i, err)
		}
		msg := [8]byte{byte(i + 10), 1, 2, 3, 4, 5, 6, 0xEE}
		if _, err := conn.Write(msg[:]); err != nil {
			conn.Close()
			t.Fatalf("tcp write %d: %v", i, err)
		}
		conn.Close()
	}

	waitWGTimeout(t, &blockedWG, 5*time.Second, fmt.Sprintf("GOMAXPROCS=%d blocked I/O waiters", procs))
	if msg := ioErr.Load(); msg != nil {
		t.Fatalf("GOMAXPROCS=%d: %s", procs, *msg)
	}
}

func TestSchedBlockingIOForwardProgress(t *testing.T) {
	for _, procs := range []int{1, 2} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runBlockingIOForwardProgress(t, procs)
		})
	}
}

func TestSchedSingleProcPipeSelfUnblock(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	for round := range 12 {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("round %d: os.Pipe: %v", round, err)
		}
		want := bytes.Repeat([]byte{byte(0x30 + round)}, 16)
		readerStarted := make(chan struct{})
		readDone := make(chan error, 1)

		go func() {
			close(readerStarted)
			buf := make([]byte, len(want))
			if _, err := io.ReadFull(r, buf); err != nil {
				readDone <- err
				return
			}
			if !bytes.Equal(buf, want) {
				readDone <- fmt.Errorf("payload mismatch: got %x want %x", buf, want)
				return
			}
			readDone <- nil
		}()

		<-readerStarted
		for range 4 {
			runtime.Gosched()
		}

		writeDone := make(chan error, 1)
		go func() {
			_, err := w.Write(want)
			writeDone <- err
		}()

		timer := time.NewTimer(5 * time.Second)
		select {
		case err := <-writeDone:
			if err != nil {
				timer.Stop()
				r.Close()
				w.Close()
				t.Fatalf("round %d: pipe write failed: %v", round, err)
			}
		case <-timer.C:
			r.Close()
			w.Close()
			t.Fatalf("round %d: writer deadlocked on GOMAXPROCS=1", round)
		}

		select {
		case err := <-readDone:
			timer.Stop()
			if err != nil {
				r.Close()
				w.Close()
				t.Fatalf("round %d: pipe read failed: %v", round, err)
			}
		case <-timer.C:
			r.Close()
			w.Close()
			t.Fatalf("round %d: reader deadlocked on GOMAXPROCS=1", round)
		}
		r.Close()
		w.Close()
	}
}

func TestSchedBlockingIORepeatedRoundsWithGC(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2} {
		runtime.GOMAXPROCS(procs)
		for round := range 6 {
			count := procs + 3
			rs := make([]*os.File, count)
			ws := make([]*os.File, count)
			for i := range count {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatalf("procs=%d round=%d pipe %d: %v", procs, round, i, err)
				}
				rs[i], ws[i] = r, w
			}

			var wg sync.WaitGroup
			var started atomic.Int32
			var failed atomic.Int32
			for i := range count {
				wg.Add(1)
				idx := i
				go func() {
					defer wg.Done()
					started.Add(1)
					var b [4]byte
					if _, err := io.ReadFull(rs[idx], b[:]); err != nil {
						failed.Add(1)
						return
					}
					if b[0] != byte(round) || b[1] != byte(idx) {
						failed.Add(1)
					}
				}()
			}

			waitDeadline := time.Now().Add(5 * time.Second)
			for started.Load() < int32(count) {
				if time.Now().After(waitDeadline) {
					for i := range count {
						rs[i].Close()
						ws[i].Close()
					}
					t.Fatalf("procs=%d round=%d: blocked readers did not start (%d/%d)", procs, round, started.Load(), count)
				}
				runtime.Gosched()
			}
			// Trigger STW GC while readers are blocked and allocate small live objects.
			keep := make([][]byte, 8)
			for i := range keep {
				keep[i] = make([]byte, 256)
				keep[i][0] = byte(round + i)
			}
			runtime.GC()

			for i := range count {
				if _, err := ws[i].Write([]byte{byte(round), byte(i), 0x77, 0x88}); err != nil {
					t.Fatalf("procs=%d round=%d write %d: %v", procs, round, i, err)
				}
			}
			waitWGTimeout(t, &wg, 5*time.Second, fmt.Sprintf("procs=%d round=%d IO+GC", procs, round))
			runtime.GC()

			for i := range count {
				rs[i].Close()
				ws[i].Close()
			}
			runtime.KeepAlive(keep)
			if failed.Load() != 0 {
				t.Fatalf("procs=%d round=%d: %d readers failed", procs, round, failed.Load())
			}
		}
	}
}

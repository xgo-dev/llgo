package sched_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"runtime/pprof"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	registerSubproc("MatrixExecChild", subprocMatrixExecChild)
	registerSubproc("MatrixSpinPipe", subprocMatrixSpinPipe)
	registerSubproc("MatrixSpinStackHijack", subprocMatrixSpinStackHijack)
	registerSubproc("MatrixSpinNetTCP", subprocMatrixSpinNetTCP)
	registerSubproc("MatrixSpinExec", subprocMatrixSpinExec)
	registerSubproc("MatrixSpinCPUProfile", subprocMatrixSpinCPUProfile)
	registerSubproc("MatrixSIGPROFGCMarkLabels", subprocMatrixSIGPROFGCMarkLabels)
	registerSubproc("MatrixSIGPROFPanicRecoverGC", subprocMatrixSIGPROFPanicRecoverGC)
}

func subprocMatrixExecChild() {
	fmt.Println("CHILD_OK")
}

// matrixSpinChunk is a pure counted compute loop with zero calls so LLGo
// strip-mines it and lowers its preemption check to the non-suspending
// runtime.preemptPoll path (~6ms per chunk on arm64).
//
//go:noinline
func matrixSpinChunk(x uint64) uint64 {
	for i := uint64(0); i < 1<<22; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		x += i ^ 0x517cc1b727220a95
	}
	return x
}

//go:noinline
func matrixNonSuspendingSpin(seed uint64, stop *atomic.Bool, started *atomic.Int32) uint64 {
	started.Add(1)
	x := seed ^ 0x9e3779b97f4a7c15
	for !stop.Load() {
		x = matrixSpinChunk(x)
	}
	return x
}

func startMatrixSpinners(n int, stop *atomic.Bool) (*sync.WaitGroup, *atomic.Uint64) {
	var started atomic.Int32
	var sink atomic.Uint64
	wg := &sync.WaitGroup{}
	for i := range n {
		wg.Add(1)
		seed := uint64(i + 1)
		go func() {
			defer wg.Done()
			sink.Add(matrixNonSuspendingSpin(seed, stop, &started))
		}()
	}
	deadline := time.Now().Add(3 * time.Second)
	for started.Load() < int32(n) && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	return wg, &sink
}

func subprocMatrixSpinPipe() {
	procs := runtime.GOMAXPROCS(0)
	var stop atomic.Bool
	spinWG, sink := startMatrixSpinners(procs, &stop)

	const rounds = 5
	var pipeWG sync.WaitGroup
	errCh := make(chan error, 2)
	r, w, err := os.Pipe()
	if err != nil {
		fmt.Printf("os.Pipe: %v\n", err)
		os.Exit(1)
	}

	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		var buf [8]byte
		for i := range rounds {
			n, rerr := io.ReadFull(r, buf[:])
			if rerr != nil || n != len(buf) {
				errCh <- fmt.Errorf("pipe read round %d: n=%d err=%v", i, n, rerr)
				return
			}
			if buf[0] != byte(i) {
				errCh <- fmt.Errorf("pipe mismatch round %d: got %d", i, buf[0])
				return
			}
		}
	}()
	go func() {
		defer pipeWG.Done()
		var buf [8]byte
		for i := range rounds {
			time.Sleep(2 * time.Millisecond)
			buf[0] = byte(i)
			if _, werr := w.Write(buf[:]); werr != nil {
				errCh <- fmt.Errorf("pipe write round %d: %v", i, werr)
				return
			}
		}
	}()

	pipeWG.Wait()
	_ = r.Close()
	_ = w.Close()
	stop.Store(true)
	spinWG.Wait()
	close(errCh)
	for e := range errCh {
		fmt.Println(e)
		os.Exit(1)
	}
	if sink.Load() == 0 {
		fmt.Println("zero sink")
		os.Exit(1)
	}
	fmt.Println("OK")
}

// subprocMatrixSpinStackHijack specifically guards against non-suspending
// preemptPoll stepping a blocking-syscall sibling on top of the spinner's OS
// stack. Main waits for the spinner to exit BEFORE unblocking the raw blocking
// pipe reader, so any stack-hijack of the reader onto the spinner's M
// deadlocks immediately.
func subprocMatrixSpinStackHijack() {
	procs := runtime.GOMAXPROCS(0)
	r, w, err := os.Pipe()
	if err != nil {
		fmt.Printf("os.Pipe: %v\n", err)
		os.Exit(1)
	}
	defer r.Close()
	defer w.Close()

	// Ensure blocking mode on Unix before spawning the reader.
	_ = r.Fd()

	var stop atomic.Bool
	var readerEntered atomic.Bool
	readerDone := make(chan error, 1)

	spinWG, sink := startMatrixSpinners(procs, &stop)
	go func() {
		// Sleep so the timer wakes this reader while spinners are actively
		// executing inside matrixNonSuspendingSpin (preemptPoll).
		time.Sleep(15 * time.Millisecond)
		readerEntered.Store(true)
		var buf [1]byte
		n, rerr := blockingPipeRead(r, buf[:])
		if rerr != nil || n != 1 || buf[0] != 'Z' {
			readerDone <- fmt.Errorf("blockingPipeRead: n=%d b=%d err=%v", n, buf[0], rerr)
			return
		}
		readerDone <- nil
	}()

	// Sleep past reader's 15ms timer so reader is the sole runnable sibling
	// stepped when the spinner hits preemptPoll, then wait for spinners to
	// exit BEFORE unblocking the raw blocking pipe reader.
	time.Sleep(50 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for !readerEntered.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	stop.Store(true)
	spinWG.Wait()

	if _, werr := w.Write([]byte{'Z'}); werr != nil {
		fmt.Printf("pipe write: %v\n", werr)
		os.Exit(1)
	}
	if rerr := <-readerDone; rerr != nil {
		fmt.Println(rerr)
		os.Exit(1)
	}
	if sink.Load() == 0 {
		fmt.Println("zero sink")
		os.Exit(1)
	}
	fmt.Println("OK")
}

func subprocMatrixSpinNetTCP() {
	procs := runtime.GOMAXPROCS(0)
	var stop atomic.Bool
	spinWG, _ := startMatrixSpinners(procs, &stop)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Printf("net.Listen: %v\n", err)
		os.Exit(1)
	}
	defer ln.Close()

	const rounds = 6
	errCh := make(chan error, 3)
	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		srv, aerr := ln.Accept()
		if aerr != nil {
			errCh <- aerr
			return
		}
		defer srv.Close()
		var buf [8]byte
		for range rounds {
			if _, rerr := io.ReadFull(srv, buf[:]); rerr != nil {
				errCh <- rerr
				return
			}
			buf[0] ^= 0x5a
			if _, werr := srv.Write(buf[:]); werr != nil {
				errCh <- werr
				return
			}
		}
	}()
	go func() {
		defer ioWG.Done()
		cli, derr := net.Dial("tcp", ln.Addr().String())
		if derr != nil {
			errCh <- derr
			return
		}
		defer cli.Close()
		var sendBuf, recvBuf [8]byte
		for i := range rounds {
			sendBuf[0] = byte(i + 1)
			if _, werr := cli.Write(sendBuf[:]); werr != nil {
				errCh <- werr
				return
			}
			if _, rerr := io.ReadFull(cli, recvBuf[:]); rerr != nil {
				errCh <- rerr
				return
			}
			if recvBuf[0] != (byte(i+1) ^ 0x5a) {
				errCh <- fmt.Errorf("tcp echo mismatch round %d", i)
				return
			}
		}
	}()

	// Also exercise in-memory net.Pipe concurrently under the same spinner load.
	pLeft, pRight := net.Pipe()
	ioWG.Add(1)
	go func() {
		defer ioWG.Done()
		defer pLeft.Close()
		var b [4]byte
		for i := range 4 {
			b[0] = byte(i)
			if _, werr := pLeft.Write(b[:]); werr != nil {
				errCh <- werr
				return
			}
		}
	}()
	var pb [4]byte
	for i := range 4 {
		if _, rerr := io.ReadFull(pRight, pb[:]); rerr != nil {
			fmt.Printf("net.Pipe read %d: %v\n", i, rerr)
			os.Exit(1)
		}
		if pb[0] != byte(i) {
			fmt.Printf("net.Pipe mismatch %d: got %d\n", i, pb[0])
			os.Exit(1)
		}
	}
	_ = pRight.Close()

	ioWG.Wait()
	stop.Store(true)
	spinWG.Wait()
	close(errCh)
	for e := range errCh {
		fmt.Println(e)
		os.Exit(1)
	}
	fmt.Println("OK")
}

func subprocMatrixSpinExec() {
	procs := runtime.GOMAXPROCS(0)
	exe, err := os.Executable()
	if err != nil {
		fmt.Printf("os.Executable: %v\n", err)
		os.Exit(1)
	}
	var stop atomic.Bool
	spinWG, _ := startMatrixSpinners(procs, &stop)

	done := make(chan error, 1)
	go func() {
		for range 2 {
			cmd := exec.Command(exe)
			cmd.Env = append(os.Environ(), schedSubprocEnv+"=MatrixExecChild")
			out, rerr := cmd.CombinedOutput()
			if rerr != nil {
				done <- fmt.Errorf("child exec failed: %v\n%s", rerr, out)
				return
			}
			if string(out) != "CHILD_OK\n" {
				done <- fmt.Errorf("unexpected child output: %q", out)
				return
			}
		}
		done <- nil
	}()

	err = <-done
	stop.Store(true)
	spinWG.Wait()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

func subprocMatrixSpinCPUProfile() {
	procs := runtime.GOMAXPROCS(0)
	var prof bytes.Buffer
	if err := pprof.StartCPUProfile(&prof); err != nil {
		fmt.Printf("StartCPUProfile: %v\n", err)
		os.Exit(1)
	}

	var stop atomic.Bool
	spinWG, _ := startMatrixSpinners(procs, &stop)

	ping := make(chan int)
	pong := make(chan int)
	var ppWG sync.WaitGroup
	ppWG.Add(1)
	go func() {
		defer ppWG.Done()
		for v := range ping {
			pong <- v + 1
		}
	}()
	for i := range 8 {
		ping <- i
		if got := <-pong; got != i+1 {
			fmt.Printf("bad pong %d\n", got)
			os.Exit(1)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(ping)
	ppWG.Wait()

	stop.Store(true)
	spinWG.Wait()
	pprof.StopCPUProfile()
	if prof.Len() == 0 {
		fmt.Println("empty CPU profile")
		os.Exit(1)
	}
	fmt.Println("OK")
}

func subprocMatrixSIGPROFGCMarkLabels() {
	var prof bytes.Buffer
	if err := pprof.StartCPUProfile(&prof); err != nil {
		fmt.Printf("StartCPUProfile: %v\n", err)
		os.Exit(1)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	workers := 4
	if runtime.GOMAXPROCS(0) == 1 {
		workers = 2
	}
	for w := range workers {
		wg.Add(1)
		wid := strconv.Itoa(w)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			type box struct {
				next *box
				data [128]byte
			}
			var keep [256]*box
			for iter := 0; !stop.Load(); iter++ {
				labels := pprof.Labels("worker", wid, "round", strconv.Itoa(iter&15))
				pprof.Do(ctx, labels, func(context.Context) {
					var acc uint64 = 1
					for k := range 4000 {
						acc = acc*6364136223846793005 + uint64(k+iter)
						if (k & 255) == 0 {
							slot := (iter + (k >> 8)) & 255
							leaf := &box{}
							keep[slot] = &box{next: leaf}
						}
					}
					if acc == 0 {
						keep[0] = nil
					}
				})
			}
			runtime.KeepAlive(keep)
		}()
	}

	// Drive frequent GC cycles while SIGPROF interrupts labeled mutators.
	for range 15 {
		runtime.GC()
		time.Sleep(4 * time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	pprof.StopCPUProfile()
	if prof.Len() == 0 {
		fmt.Println("empty CPU profile")
		os.Exit(1)
	}
	fmt.Println("OK")
}

//go:noinline
func matrixPanicRecoverStep(i int) (out int) {
	defer func() {
		if r := recover(); r != nil {
			out = i + 1
		}
	}()
	panic(i)
}

// subprocMatrixSIGPROFPanicRecoverGC exercises SIGPROF sampling while workers
// continuously unwind panics (with gTLS.ehActive != 0) alongside frequent GC
// cycles, guarding against rtProfSigHandler leaking rtProfInHandler on an
// interrupted panic unwind.
func subprocMatrixSIGPROFPanicRecoverGC() {
	var prof bytes.Buffer
	if err := pprof.StartCPUProfile(&prof); err != nil {
		fmt.Printf("StartCPUProfile: %v\n", err)
		os.Exit(1)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	workers := 4
	if runtime.GOMAXPROCS(0) == 1 {
		workers = 2
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var sum int
			for i := 0; !stop.Load(); i++ {
				sum += matrixPanicRecoverStep(i)
			}
			if sum == -1 {
				fmt.Println(sum)
			}
		}()
	}

	for range 10 {
		runtime.GC()
		time.Sleep(4 * time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	pprof.StopCPUProfile()
	if prof.Len() == 0 {
		fmt.Println("empty CPU profile")
		os.Exit(1)
	}
	fmt.Println("OK")
}

// TestMatrixTightNonSuspendingLoopWithBlockingSiblings stresses pure
// non-suspending tight compute loops alongside blocking OS syscalls (os.Pipe,
// TCP/net.Pipe, os/exec, and CPU profiling) under GOMAXPROCS=1, 2, and 4.
func TestMatrixTightNonSuspendingLoopWithBlockingSiblings(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption/subprocess on wasm")
	}
	cases := []struct {
		name string
		mode string
	}{
		{"os_pipe", "MatrixSpinPipe"},
		{"stack_hijack", "MatrixSpinStackHijack"},
		{"net_tcp", "MatrixSpinNetTCP"},
		{"os_exec", "MatrixSpinExec"},
		{"cpu_profile", "MatrixSpinCPUProfile"},
	}
	for _, procs := range []int{1, 2, 4} {
		for _, tc := range cases {
			name := fmt.Sprintf("GOMAXPROCS_%d/%s", procs, tc.name)
			t.Run(name, func(t *testing.T) {
				out, err := runSubproc(t, tc.mode, 8*time.Second, fmt.Sprintf("GOMAXPROCS=%d", procs))
				if err != nil {
					t.Fatalf("%s failed: %v\noutput:\n%s", name, err, out)
				}
				if out != "OK\n" {
					t.Fatalf("%s: want %q, got %q", name, "OK\n", out)
				}
			})
		}
	}
}

// TestMatrixSIGPROFDuringGCMarkWithLabels stresses SIGPROF sampling with
// active goroutine profiler labels concurrently with GC marking.
func TestMatrixSIGPROFDuringGCMarkWithLabels(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no SIGPROF/subprocess on wasm")
	}
	for _, procs := range []int{1, 4} {
		name := fmt.Sprintf("GOMAXPROCS_%d", procs)
		t.Run(name, func(t *testing.T) {
			out, err := runSubproc(t, "MatrixSIGPROFGCMarkLabels", 20*time.Second, fmt.Sprintf("GOMAXPROCS=%d", procs))
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", name, err, out)
			}
			if out != "OK\n" {
				t.Fatalf("%s: want %q, got %q", name, "OK\n", out)
			}
		})
	}
}

// TestMatrixSIGPROFDuringPanicRecoverAndGC stresses SIGPROF sampling while
// goroutines actively unwind panics via defer/recover alongside STW GC cycles.
func TestMatrixSIGPROFDuringPanicRecoverAndGC(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no SIGPROF/subprocess on wasm")
	}
	for _, procs := range []int{1, 4} {
		name := fmt.Sprintf("GOMAXPROCS_%d", procs)
		t.Run(name, func(t *testing.T) {
			out, err := runSubproc(t, "MatrixSIGPROFPanicRecoverGC", 20*time.Second, fmt.Sprintf("GOMAXPROCS=%d", procs))
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", name, err, out)
			}
			if out != "OK\n" {
				t.Fatalf("%s: want %q, got %q", name, "OK\n", out)
			}
		})
	}
}

//go:build !windows && !wasm

package multicore

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func init() {
	multicoreSubprocessModes["gmp_exec_stdin"] = runGMPExecStdinSubprocess
	multicoreSubprocessModes["gmp_lockthread_churn"] = runGMPLockThreadChurnSubprocess
}

func runGMPExecStdinSubprocess() {
	procs := runtime.GOMAXPROCS(0)
	workers := procs * 2
	if workers < 4 {
		workers = 4
	}
	payload := strings.Repeat("llgo-gmp-stdin-handoff-check\n", 128)
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		id := i
		go func() {
			defer wg.Done()
			for round := 0; round < 3; round++ {
				cmd := exec.Command("/bin/cat")
				cmd.Stdin = strings.NewReader(payload)
				var out bytes.Buffer
				cmd.Stdout = &out
				if err := cmd.Run(); err != nil {
					errs <- fmt.Errorf("worker %d round %d: %v", id, round, err)
					return
				}
				if out.String() != payload {
					errs <- fmt.Errorf("worker %d round %d: output mismatch len=%d want=%d", id, round, out.Len(), len(payload))
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		panic(err)
	}
	fmt.Printf("PASS exec_stdin procs=%d workers=%d\n", procs, workers)
}

func runGMPLockOSThreadCheck() {
	ping := make(chan int)
	pong := make(chan int)
	done := make(chan error, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid0 := gmpCurrentOSThreadID()
		if isLLGoRuntime && tid0 == 0 {
			done <- fmt.Errorf("currentOSThreadID returned 0")
			return
		}
		for i := 0; i < 16; i++ {
			ping <- i
			v := <-pong
			if v != i*2 {
				done <- fmt.Errorf("bad pong value")
				return
			}
			runtime.Gosched()
			if i%4 == 0 {
				time.Sleep(2 * time.Millisecond)
			}
			if tid0 != 0 {
				if cur := gmpCurrentOSThreadID(); cur != tid0 {
					done <- fmt.Errorf("LockOSThread migrated OS thread at iter %d: %x -> %x", i, tid0, cur)
					return
				}
			}
		}
		done <- nil
	}()

	for i := 0; i < 16; i++ {
		v := <-ping
		pong <- v * 2
	}
	if err := <-done; err != nil {
		panic(err)
	}
}

func runGMPLockOSThreadPipePollCheck() {
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	defer r.Close()
	defer w.Close()

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid0 := gmpCurrentOSThreadID()
		if isLLGoRuntime && tid0 == 0 {
			done <- fmt.Errorf("pipe poll currentOSThreadID returned 0")
			return
		}
		close(ready)
		var buf [8]byte
		for round := 0; round < 4; round++ {
			if _, err := io.ReadFull(r, buf[:]); err != nil {
				done <- fmt.Errorf("pipe read round %d: %v", round, err)
				return
			}
			want := fmt.Sprintf("msg-%04d", round)
			if string(buf[:]) != want {
				done <- fmt.Errorf("pipe read round %d: got %q want %q", round, string(buf[:]), want)
				return
			}
			if tid0 != 0 {
				if cur := gmpCurrentOSThreadID(); cur != tid0 {
					done <- fmt.Errorf("LockOSThread migrated across pipe netpoll round %d: %x -> %x", round, tid0, cur)
					return
				}
			}
		}
		done <- nil
	}()

	<-ready
	for round := 0; round < 4; round++ {
		time.Sleep(5 * time.Millisecond)
		msg := fmt.Sprintf("msg-%04d", round)
		if _, err := w.Write([]byte(msg)); err != nil {
			panic(err)
		}
	}
	if err := <-done; err != nil {
		panic(err)
	}
}

func runGMPGOMAXPROCSChurnCheck() {
	const workers = 12
	var wg sync.WaitGroup
	ch := make(chan int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		id := i
		go func() {
			defer wg.Done()
			sum := 0
			for j := 0; j < 200; j++ {
				sum += id + j
				if j%25 == 0 {
					runtime.Gosched()
				}
			}
			ch <- sum
		}()
	}
	for _, n := range []int{4, 1, 4, 2, 1, 4} {
		runtime.GOMAXPROCS(n)
		time.Sleep(2 * time.Millisecond)
	}
	wg.Wait()
	close(ch)
	cnt := 0
	for range ch {
		cnt++
	}
	if cnt != workers {
		panic(fmt.Sprintf("stranded goroutines across GOMAXPROCS churn: got %d want %d", cnt, workers))
	}
}

func runGMPLockThreadChurnSubprocess() {
	initProcs := runtime.GOMAXPROCS(0)
	runGMPLockOSThreadCheck()
	runGMPLockOSThreadPipePollCheck()
	runGMPGOMAXPROCSChurnCheck()
	fmt.Printf("PASS lockthread_gomaxprocs init=%d\n", initProcs)
}

// TestGMP_ExecStdinPipeConcurrency verifies os/exec + cmd.Stdin + cmd.Wait
// across both GOMAXPROCS=1 and GOMAXPROCS=4 when all workers enter syscall.Wait4.
func TestGMP_ExecStdinPipeConcurrency(t *testing.T) {
	for _, procs := range []string{"GOMAXPROCS=1", "GOMAXPROCS=4"} {
		t.Run(procs, func(t *testing.T) {
			out, err := runMulticoreSubprocessWithEnv(t, "gmp_exec_stdin", 30*time.Second, procs)
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", procs, err, out)
			}
			trimmed := strings.TrimSpace(out)
			if !strings.HasPrefix(trimmed, "PASS exec_stdin ") {
				t.Fatalf("%s unexpected output: %q", procs, trimmed)
			}
			t.Logf("%s: %s", procs, trimmed)
		})
	}
}

// TestGMP_LockOSThreadAndGOMAXPROCSChurn verifies LockOSThread OS-thread
// pinning across channels, pipe netpoll, sleep, Gosched, and GOMAXPROCS churn.
func TestGMP_LockOSThreadAndGOMAXPROCSChurn(t *testing.T) {
	for _, procs := range []string{"GOMAXPROCS=1", "GOMAXPROCS=4"} {
		t.Run(procs, func(t *testing.T) {
			out, err := runMulticoreSubprocessWithEnv(t, "gmp_lockthread_churn", 30*time.Second, procs)
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", procs, err, out)
			}
			trimmed := strings.TrimSpace(out)
			if !strings.HasPrefix(trimmed, "PASS lockthread_gomaxprocs ") {
				t.Fatalf("%s unexpected output: %q", procs, trimmed)
			}
			t.Logf("%s: %s", procs, trimmed)
		})
	}
}

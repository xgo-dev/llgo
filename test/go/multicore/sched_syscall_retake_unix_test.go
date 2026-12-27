//go:build unix

package multicore

import (
	"fmt"
	"os/signal"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// ignoreSigpipeForNetRace works around LLGo's Unix runtime not yet installing
// a default SIGPIPE handler at startup (unlike Go's runtime.initsig), so
// concurrent Write vs peer Close exercises netpoll EPIPE error handling cleanly.
func ignoreSigpipeForNetRace() {
	if isLLGoRuntime {
		signal.Ignore(syscall.SIGPIPE)
	}
}

func openBlockingRawPipe() (int, int, error) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		return -1, -1, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	return fds[0], fds[1], nil
}

func readFullBlockingSyscall(fd int, dst []byte) error {
	off := 0
	for off < len(dst) {
		n, err := syscall.Read(fd, dst[off:])
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("unexpected EOF after %d/%d bytes", off, len(dst))
		}
		off += n
	}
	return nil
}

func writeFullBlockingSyscall(fd int, src []byte) error {
	off := 0
	for off < len(src) {
		n, err := syscall.Write(fd, src[off:])
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		off += n
	}
	return nil
}

// TestSchedSyscallRetakeSingleProcSelfUnblock proves that under GOMAXPROCS(1),
// a goroutine blocked in a true kernel read(2) syscall (without O_NONBLOCK)
// has its P retaken by sysmon so a second goroutine can run, perform work,
// and write to the pipe to unblock the first goroutine without self-deadlock.
func TestSchedSyscallRetakeSingleProcSelfUnblock(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	for round := range 5 {
		rfd, wfd, err := openBlockingRawPipe()
		if err != nil {
			t.Fatalf("round %d: syscall.Pipe: %v", round, err)
		}
		want := [8]byte{byte(round + 1), 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77}
		entered := make(chan struct{})
		readErr := make(chan error, 1)

		go func() {
			close(entered)
			var got [8]byte
			if err := readFullBlockingSyscall(rfd, got[:]); err != nil {
				readErr <- err
				return
			}
			if got != want {
				readErr <- fmt.Errorf("payload mismatch: got %x want %x", got, want)
				return
			}
			readErr <- nil
		}()

		<-entered
		// Spawn a peer goroutine that must run after sysmon retakes P from the
		// goroutine blocked in kernel read(2), do channel work, then unblock it.
		writeErr := make(chan error, 1)
		go func() {
			ch := make(chan int, 1)
			ch <- round + 10
			if got := <-ch; got != round+10 {
				writeErr <- fmt.Errorf("chan value mismatch: %d", got)
				return
			}
			writeErr <- writeFullBlockingSyscall(wfd, want[:])
		}()

		timer := time.NewTimer(5 * time.Second)
		select {
		case err := <-writeErr:
			if err != nil {
				timer.Stop()
				syscall.Close(rfd)
				syscall.Close(wfd)
				t.Fatalf("round %d: writer failed: %v", round, err)
			}
		case <-timer.C:
			syscall.Close(wfd)
			syscall.Close(rfd)
			t.Fatalf("round %d: writer starved on GOMAXPROCS=1 while reader blocked in syscall.Read", round)
		}
		select {
		case err := <-readErr:
			timer.Stop()
			if err != nil {
				syscall.Close(rfd)
				syscall.Close(wfd)
				t.Fatalf("round %d: reader failed: %v", round, err)
			}
		case <-timer.C:
			syscall.Close(wfd)
			syscall.Close(rfd)
			t.Fatalf("round %d: reader failed to exit syscall on GOMAXPROCS=1", round)
		}
		syscall.Close(rfd)
		syscall.Close(wfd)
	}
}

// TestSchedSyscallRetakeMultiBlockedWithGC blocks K > P OS threads in genuine
// blocking kernel read(2) syscalls while verifying that CPU/channel goroutines
// keep making forward progress and STW GC cycles complete cleanly BEFORE the
// blocked syscalls are released, across repeated rounds.
func TestSchedSyscallRetakeMultiBlockedWithGC(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)
			for round := range 3 {
				count := procs + 3
				rfds := make([]int, count)
				wfds := make([]int, count)
				for i := range count {
					r, w, err := openBlockingRawPipe()
					if err != nil {
						t.Fatalf("round %d pipe %d: %v", round, i, err)
					}
					rfds[i], wfds[i] = r, w
				}

				var started atomic.Int32
				var wg sync.WaitGroup
				var errMsg atomic.Pointer[string]
				recordErr := func(msg string) {
					s := msg
					errMsg.CompareAndSwap(nil, &s)
				}

				for i := range count {
					wg.Add(1)
					idx := i
					go func() {
						defer wg.Done()
						started.Add(1)
						var buf [8]byte
						if err := readFullBlockingSyscall(rfds[idx], buf[:]); err != nil {
							recordErr(fmt.Sprintf("round %d reader %d: %v", round, idx, err))
							return
						}
						if buf[0] != byte(round+1) || buf[1] != byte(idx) || buf[7] != 0xC3 {
							recordErr(fmt.Sprintf("round %d reader %d bad payload %x", round, idx, buf))
						}
					}()
				}

				deadline := time.Now().Add(5 * time.Second)
				for started.Load() < int32(count) {
					if time.Now().After(deadline) {
						t.Fatalf("round %d: only %d/%d syscall readers entered", round, started.Load(), count)
					}
					runtime.Gosched()
				}

				// Run CPU + channel work AND STW GC cycles while all K > P OS
				// threads remain blocked inside kernel read(2).
				progDone := make(chan int, 1)
				go func() {
					var pwg sync.WaitGroup
					var sum atomic.Int64
					for w := range procs + 2 {
						pwg.Add(1)
						id := w
						go func() {
							defer pwg.Done()
							c := make(chan int)
							go func() {
								for k := 1; k <= 25; k++ {
									c <- id*100 + k
								}
							}()
							var local int64
							for range 25 {
								local += int64(<-c)
							}
							sum.Add(local)
						}()
					}
					for range 3 {
						_ = make([]byte, 4096)
						runtime.GC()
					}
					pwg.Wait()
					progDone <- int(sum.Load())
				}()

				timer := time.NewTimer(5 * time.Second)
				select {
				case got := <-progDone:
					timer.Stop()
					if got <= 0 {
						t.Fatalf("round %d: unexpected zero progress checksum", round)
					}
				case <-timer.C:
					for i := range count {
						syscall.Close(wfds[i])
						syscall.Close(rfds[i])
					}
					t.Fatalf("round %d: CPU/GC progress stalled while %d threads blocked in read(2)", round, count)
				}

				for i := range count {
					msg := [8]byte{byte(round + 1), byte(i), 1, 2, 3, 4, 5, 0xC3}
					if err := writeFullBlockingSyscall(wfds[i], msg[:]); err != nil {
						t.Fatalf("round %d write %d: %v", round, i, err)
					}
				}
				waitWGTimeout(t, &wg, 5*time.Second, fmt.Sprintf("procs=%d round=%d syscall readers", procs, round))
				runtime.GC()

				for i := range count {
					syscall.Close(rfds[i])
					syscall.Close(wfds[i])
				}
				if p := errMsg.Load(); p != nil {
					t.Fatal(*p)
				}
			}
		})
	}
}

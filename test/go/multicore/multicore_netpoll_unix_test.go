//go:build unix

package multicore

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func nonblockOSPipe() (*os.File, *os.File, error) {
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

func TestMulticorePipeNetpollSTWGCStorm(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	const pairs = 4
	const reqsPerPair = 60

	var stopGC atomic.Bool
	var gcCycles, totalBytes atomic.Int64
	var gcWG, churnWG, ioWG sync.WaitGroup

	for g := range 2 {
		gcWG.Add(1)
		id := byte(g)
		go func() {
			defer gcWG.Done()
			for !stopGC.Load() {
				b := make([]byte, 256)
				b[0] = id
				runtime.GC()
				gcCycles.Add(1)
				time.Sleep(100 * time.Microsecond)
			}
		}()
	}

	// Concurrent channel/select/cframe churn goroutines contending on runtime
	// locks simultaneously with netpoll waits and STW GC cycles.
	for range 2 {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			c1 := make(chan int)
			c2 := make(chan int)
			for i := range 120 {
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

	for p := range pairs {
		c2sR, c2sW, err := nonblockOSPipe()
		if err != nil {
			t.Fatalf("nonblockOSPipe c2s: %v", err)
		}
		s2cR, s2cW, err := nonblockOSPipe()
		if err != nil {
			t.Fatalf("nonblockOSPipe s2c: %v", err)
		}
		if err := c2sR.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Fatalf("c2sR SetReadDeadline: %v", err)
		}
		if err := s2cR.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Fatalf("s2cR SetReadDeadline: %v", err)
		}

		ioWG.Add(2)
		go func(r, w *os.File) {
			defer ioWG.Done()
			defer r.Close()
			defer w.Close()
			var buf [16]byte
			for {
				if _, err := io.ReadFull(r, buf[:]); err != nil {
					return
				}
				for j := range buf {
					buf[j] ^= 0x5A
				}
				if _, err := w.Write(buf[:]); err != nil {
					return
				}
			}
		}(c2sR, s2cW)

		id := p
		go func(r, w *os.File) {
			defer ioWG.Done()
			defer r.Close()
			defer w.Close()
			var req, resp [16]byte
			for round := range reqsPerPair {
				for j := range req {
					req[j] = byte(id*31 + round + j)
				}
				if _, err := w.Write(req[:]); err != nil {
					panic(fmt.Sprintf("client write: %v", err))
				}
				if _, err := io.ReadFull(r, resp[:]); err != nil {
					panic(fmt.Sprintf("client read: %v", err))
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

	wantBytes := int64(pairs * reqsPerPair * 16)
	if totalBytes.Load() != wantBytes || gcCycles.Load() == 0 {
		t.Fatalf("netpoll storm bytes=%d (want %d) gcCycles=%d", totalBytes.Load(), wantBytes, gcCycles.Load())
	}
}

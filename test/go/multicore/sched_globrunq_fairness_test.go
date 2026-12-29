package multicore

import (
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSchedGlobRunqPeriodicFairnessTimersNetpollAndLocal verifies that under
// sustained global-runqueue inflow (overflowing local P runqueues into
// globrunq on both GOMAXPROCS=1 and GOMAXPROCS=4), timers, TCP loopback
// netpoll I/O, and already-queued local goroutines all make timely progress
// without starvation.
func TestSchedGlobRunqPeriodicFairnessTimersNetpollAndLocal(t *testing.T) {
	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("Procs%d", procs), func(t *testing.T) {
			defer withGOMAXPROCS(procs)()

			var stop atomic.Bool
			var floodWG sync.WaitGroup
			var floodDone atomic.Int64

			// Continuous global-runqueue inflow: spawn 400 goroutines per burst
			// (exceeding local 256-slot runq so surplus overflows to globrunq).
			floodWG.Add(1)
			go func() {
				defer floodWG.Done()
				for !stop.Load() {
					var burst sync.WaitGroup
					const burstN = 400
					burst.Add(burstN)
					for range burstN {
						go func() {
							runtime.Gosched()
							floodDone.Add(1)
							burst.Done()
						}()
					}
					burst.Wait()
				}
			}()

			// 1. Local goroutine progress alongside continuous globrunq inflow.
			localDone := make(chan struct{})
			go func() {
				for range 64 {
					runtime.Gosched()
				}
				close(localDone)
			}()

			// 2. Timer latency check under continuous globrunq inflow.
			timerDone := make(chan error, 1)
			go func() {
				for i := range 10 {
					tm := time.NewTimer(2 * time.Millisecond)
					select {
					case <-tm.C:
					case <-time.After(3 * time.Second):
						tm.Stop()
						timerDone <- fmt.Errorf("timer %d starved under globrunq inflow", i)
						return
					}
				}
				timerDone <- nil
			}()

			// 3. Netpoll TCP loopback echo progress under continuous globrunq inflow.
			netDone := make(chan error, 1)
			go func() {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					netDone <- fmt.Errorf("net.Listen: %w", err)
					return
				}
				defer ln.Close()

				srvErr := make(chan error, 1)
				go func() {
					conn, err := ln.Accept()
					if err != nil {
						srvErr <- err
						return
					}
					defer conn.Close()
					var buf [32]byte
					for range 16 {
						if _, err := io.ReadFull(conn, buf[:]); err != nil {
							srvErr <- err
							return
						}
						if _, err := conn.Write(buf[:]); err != nil {
							srvErr <- err
							return
						}
					}
					srvErr <- nil
				}()

				conn, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
				if err != nil {
					netDone <- fmt.Errorf("net.DialTimeout: %w", err)
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

				var sendBuf, recvBuf [32]byte
				for i := range 16 {
					sendBuf[0] = byte(i + 1)
					if _, err := conn.Write(sendBuf[:]); err != nil {
						netDone <- fmt.Errorf("client write %d: %w", i, err)
						return
					}
					if _, err := io.ReadFull(conn, recvBuf[:]); err != nil {
						netDone <- fmt.Errorf("client read %d: %w", i, err)
						return
					}
					if recvBuf[0] != sendBuf[0] {
						netDone <- fmt.Errorf("echo mismatch at %d: got %d want %d", i, recvBuf[0], sendBuf[0])
						return
					}
				}
				netDone <- <-srvErr
			}()

			deadline := time.NewTimer(8 * time.Second)
			defer deadline.Stop()

			select {
			case <-localDone:
			case <-deadline.C:
				stop.Store(true)
				floodWG.Wait()
				t.Fatalf("local goroutines starved under globrunq inflow (procs=%d)", procs)
			}

			select {
			case err := <-timerDone:
				if err != nil {
					stop.Store(true)
					floodWG.Wait()
					t.Fatal(err)
				}
			case <-deadline.C:
				stop.Store(true)
				floodWG.Wait()
				t.Fatalf("timers starved under globrunq inflow (procs=%d)", procs)
			}

			select {
			case err := <-netDone:
				if err != nil {
					stop.Store(true)
					floodWG.Wait()
					t.Fatal(err)
				}
			case <-deadline.C:
				stop.Store(true)
				floodWG.Wait()
				t.Fatalf("netpoll TCP echo starved under globrunq inflow (procs=%d)", procs)
			}

			stop.Store(true)
			floodWG.Wait()
			if floodDone.Load() == 0 {
				t.Fatalf("globrunq flood workers made zero progress")
			}
		})
	}
}

// TestSchedGlobRunqMultiWakeGoschedDrain exercises single-P Gosched waiting on
// a large global-runqueue backlog (2,000 parked goroutines) to ensure periodic
// multi-G global pops drain rapidly without excessive Gosched spinning.
func TestSchedGlobRunqMultiWakeGoschedDrain(t *testing.T) {
	defer withGOMAXPROCS(1)()
	const n = 2000
	runParkedGoroutineCycle(t, n, nil)
}

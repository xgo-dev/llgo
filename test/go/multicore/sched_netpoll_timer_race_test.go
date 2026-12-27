package multicore

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func isExpectedNetRaceErr(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Peer reset / broken pipe / aborted connection errors are expected when
	// one side closes concurrently during active Read/Write. Keep this an
	// explicit allow-list rather than matching every *net.OpError.
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ENOTCONN)
}

func TestSchedNetpollDeadlineCloseRace(t *testing.T) {
	if isExpectedNetRaceErr(&net.OpError{Op: "read", Net: "tcp", Err: errors.New("synthetic")}) {
		t.Fatal("isExpectedNetRaceErr must not accept arbitrary *net.OpError values")
	}
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// Run a normal loopback TCP echo pair alongside the deadline/close race
	// storm to verify zero cross-fd wakeup corruption or pollDesc reuse bugs.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echoLn.Close()

	var echoErr atomic.Pointer[string]
	recordEchoErr := func(msg string) {
		s := msg
		echoErr.CompareAndSwap(nil, &s)
	}

	var echoWG sync.WaitGroup
	echoWG.Add(2)
	go func() {
		defer echoWG.Done()
		conn, err := echoLn.Accept()
		if err != nil {
			recordEchoErr(fmt.Sprintf("echo accept: %v", err))
			return
		}
		defer conn.Close()
		var buf [32]byte
		for {
			if _, err := io.ReadFull(conn, buf[:]); err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				recordEchoErr(fmt.Sprintf("echo server read: %v", err))
				return
			}
			for i := range buf {
				buf[i] ^= 0x3C
			}
			if _, err := conn.Write(buf[:]); err != nil {
				recordEchoErr(fmt.Sprintf("echo server write: %v", err))
				return
			}
		}
	}()

	go func() {
		defer echoWG.Done()
		conn, err := net.DialTimeout("tcp", echoLn.Addr().String(), 3*time.Second)
		if err != nil {
			recordEchoErr(fmt.Sprintf("echo dial: %v", err))
			return
		}
		defer conn.Close()
		var req, resp [32]byte
		for round := range 160 {
			for i := range req {
				req[i] = byte(round*13 + i)
			}
			if _, err := conn.Write(req[:]); err != nil {
				recordEchoErr(fmt.Sprintf("echo client write %d: %v", round, err))
				return
			}
			if _, err := io.ReadFull(conn, resp[:]); err != nil {
				recordEchoErr(fmt.Sprintf("echo client read %d: %v", round, err))
				return
			}
			for i := range resp {
				if resp[i] != (req[i] ^ 0x3C) {
					recordEchoErr(fmt.Sprintf("echo payload mismatch at round %d byte %d", round, i))
					return
				}
			}
		}
	}()

	// Race Read/Write against rapid SetReadDeadline (past, near-future, clear)
	// and Close from multiple goroutines.
	stormLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("storm listen: %v", err)
	}
	defer stormLn.Close()

	var raceErr atomic.Pointer[string]
	recordRaceErr := func(msg string) {
		s := msg
		raceErr.CompareAndSwap(nil, &s)
	}

	for iter := range 16 {
		accepted := make(chan net.Conn, 1)
		acceptErr := make(chan error, 1)
		go func() {
			c, err := stormLn.Accept()
			if err != nil {
				acceptErr <- err
				return
			}
			accepted <- c
		}()

		client, err := net.DialTimeout("tcp", stormLn.Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatalf("iter %d dial: %v", iter, err)
		}
		var server net.Conn
		select {
		case server = <-accepted:
		case err := <-acceptErr:
			client.Close()
			t.Fatalf("iter %d accept: %v", iter, err)
		}

		var iterWG sync.WaitGroup
		stopMut := make(chan struct{})

		// Reader goroutine contending with deadlines and close.
		iterWG.Add(1)
		go func() {
			defer iterWG.Done()
			var buf [64]byte
			for range 12 {
				_, err := server.Read(buf[:])
				if err != nil {
					if !isExpectedNetRaceErr(err) {
						recordRaceErr(fmt.Sprintf("iter %d unexpected read err: %v", iter, err))
					}
					if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
						return
					}
				}
			}
		}()

		// Writer goroutine sending small bursts until close/error.
		iterWG.Add(1)
		go func() {
			defer iterWG.Done()
			payload := [16]byte{1, 2, 3, 4, 5, 6, 7, 8}
			for range 8 {
				if _, err := client.Write(payload[:]); err != nil {
					if !isExpectedNetRaceErr(err) {
						recordRaceErr(fmt.Sprintf("iter %d unexpected write err: %v", iter, err))
					}
					return
				}
				runtime.Gosched()
			}
		}()

		// Deadline mutator rapidly alternating past, near-future, and cleared deadlines.
		iterWG.Add(1)
		go func() {
			defer iterWG.Done()
			for step := 0; ; step++ {
				select {
				case <-stopMut:
					return
				default:
				}
				switch step % 3 {
				case 0:
					_ = server.SetReadDeadline(time.Now().Add(-time.Millisecond))
				case 1:
					_ = server.SetReadDeadline(time.Now().Add(2 * time.Millisecond))
				case 2:
					_ = server.SetReadDeadline(time.Time{})
				}
				runtime.Gosched()
			}
		}()

		// Closer goroutine closes both ends after a few scheduling steps.
		iterWG.Add(1)
		go func() {
			defer iterWG.Done()
			for range 6 {
				runtime.Gosched()
			}
			if iter%2 == 0 {
				_ = server.Close()
				_ = client.Close()
			} else {
				_ = client.Close()
				_ = server.Close()
			}
			close(stopMut)
		}()

		waitWGTimeout(t, &iterWG, 5*time.Second, fmt.Sprintf("netpoll race iter %d", iter))
	}

	waitWGTimeout(t, &echoWG, 5*time.Second, "concurrent loopback echo pair")
	if p := raceErr.Load(); p != nil {
		t.Fatal(*p)
	}
	if p := echoErr.Load(); p != nil {
		t.Fatal(*p)
	}
}

func TestSchedTimerStopResetIntegrity(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 8} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)

			t.Run("StopTrueNeverDelivers", func(t *testing.T) {
				const count = 64
				timers := make([]*time.Timer, count)
				stoppedTrue := make([]bool, count)
				for i := range count {
					timers[i] = time.NewTimer(time.Duration(20+(i%10)) * time.Millisecond)
				}
				var wg sync.WaitGroup
				for i := range count {
					wg.Add(1)
					idx := i
					go func() {
						defer wg.Done()
						stoppedTrue[idx] = timers[idx].Stop()
					}()
				}
				waitWGTimeout(t, &wg, 5*time.Second, "timer Stop workers")

				// Wait past the longest original 29ms deadline with margin.
				time.Sleep(45 * time.Millisecond)

				trueCount := 0
				for i := range count {
					if !stoppedTrue[i] {
						continue
					}
					trueCount++
					select {
					case <-timers[i].C:
						t.Fatalf("timer %d delivered a tick after Stop() returned true", i)
					default:
					}
				}
				if trueCount == 0 {
					t.Fatal("expected at least one Stop() to return true")
				}
			})

			t.Run("ResetActiveNeverFiresEarly", func(t *testing.T) {
				const count = 64
				timers := make([]*time.Timer, count)
				resetTrue := make([]bool, count)
				for i := range count {
					timers[i] = time.NewTimer(20 * time.Millisecond)
				}
				var wg sync.WaitGroup
				for i := range count {
					wg.Add(1)
					idx := i
					go func() {
						defer wg.Done()
						resetTrue[idx] = timers[idx].Reset(10 * time.Second)
					}()
				}
				waitWGTimeout(t, &wg, 5*time.Second, "timer Reset workers")

				// Wait past the original 20ms deadline; reset timers must NOT fire early.
				time.Sleep(45 * time.Millisecond)

				trueCount := 0
				for i := range count {
					if resetTrue[i] {
						trueCount++
						select {
						case <-timers[i].C:
							t.Fatalf("timer %d fired early from old deadline after Reset(10s) returned true", i)
						default:
						}
					}
					timers[i].Stop()
				}
				if trueCount == 0 {
					t.Fatal("expected at least one Reset() to return true")
				}
			})

			t.Run("ResetAndStopExpiredDrainStaleTick", func(t *testing.T) {
				// Verify Go 1.23+ synchronous timer channel contract: an already-fired
				// timer whose Reset(10s) or Stop() returns false must NOT retain a
				// stale tick in t.C.
				const count = 16
				resetTimers := make([]*time.Timer, count)
				stopTimers := make([]*time.Timer, count)
				for i := range count {
					resetTimers[i] = time.NewTimer(time.Millisecond)
					stopTimers[i] = time.NewTimer(time.Millisecond)
				}
				time.Sleep(15 * time.Millisecond)
				staleReset := 0
				staleStop := 0
				for i := range count {
					resetTimers[i].Reset(10 * time.Second)
					select {
					case <-resetTimers[i].C:
						staleReset++
					default:
					}
					resetTimers[i].Stop()

					stopTimers[i].Stop()
					select {
					case <-stopTimers[i].C:
						staleStop++
					default:
					}
				}
				if staleReset > 0 || staleStop > 0 {
					t.Fatalf("observed stale ticks after expiry: reset=%d/%d stop=%d/%d",
						staleReset, count, staleStop, count)
				}
			})

			t.Run("AfterFuncConcurrentStopReset", func(t *testing.T) {
				const count = 48
				var fired [count]atomic.Int32
				var armedFinal [count]atomic.Bool
				var baseline [count]atomic.Int32
				var stoppedFinal [count]atomic.Bool
				timers := make([]*time.Timer, count)
				var fireWG sync.WaitGroup
				fireWG.Add(count / 2)

				// Use a 10s deadline during churn and record a per-timer baseline
				// after stopping churn so arbitrary scheduling pauses under
				// GOMAXPROCS(1) -race cannot produce false positives.
				for i := range count {
					idx := i
					timers[idx] = time.AfterFunc(10*time.Second, func() {
						n := fired[idx].Add(1)
						if idx%2 == 1 && armedFinal[idx].Load() && n-baseline[idx].Load() == 1 {
							fireWG.Done()
						}
					})
				}

				var wg sync.WaitGroup
				for i := range count {
					wg.Add(1)
					idx := i
					go func() {
						defer wg.Done()
						for step := range 5 {
							if step%2 == 0 {
								timers[idx].Reset(10 * time.Second)
							} else {
								timers[idx].Stop()
							}
							runtime.Gosched()
						}
						timers[idx].Stop()
						baseline[idx].Store(fired[idx].Load())
						if idx%2 == 0 {
							// Arm a short 25ms deadline and immediately Stop() so any
							// leaked timer would fire during the post-wait margin.
							timers[idx].Reset(25 * time.Millisecond)
							stoppedFinal[idx].Store(timers[idx].Stop())
						} else {
							armedFinal[idx].Store(true)
							timers[idx].Reset(5 * time.Millisecond)
						}
					}()
				}
				waitWGTimeout(t, &wg, 5*time.Second, "AfterFunc Stop/Reset churn")
				waitWGTimeout(t, &fireWG, 5*time.Second, "AfterFunc final Reset callbacks")

				// Wait past the 25ms deadline of stopped even timers to catch any
				// erroneous callback firing after Stop() returned true.
				time.Sleep(45 * time.Millisecond)

				stoppedObserved := 0
				for i := range count {
					delta := fired[i].Load() - baseline[i].Load()
					if i%2 == 0 && stoppedFinal[i].Load() {
						stoppedObserved++
						if delta != 0 {
							t.Fatalf("AfterFunc %d ran %d times after final Stop() returned true", i, delta)
						}
					}
					if i%2 == 1 && delta != 1 {
						t.Fatalf("AfterFunc %d fired %d times after final Reset(5ms), want 1", i, delta)
					}
				}
				if stoppedObserved == 0 {
					t.Fatal("expected at least one even AfterFunc final Stop() to return true")
				}
			})

			t.Run("SharedTimerConcurrentStopResetNoDeadlock", func(t *testing.T) {
				// Multiple goroutines racing Stop() and Reset() on the same
				// time.AfterFunc must never panic or deadlock.
				var fired atomic.Int64
				tm := time.AfterFunc(100*time.Millisecond, func() {
					fired.Add(1)
				})
				var wg sync.WaitGroup
				for w := range 4 {
					wg.Add(1)
					id := w
					go func() {
						defer wg.Done()
						for step := range 60 {
							if (id+step)%2 == 0 {
								tm.Reset(50 * time.Millisecond)
							} else {
								tm.Stop()
							}
							if step&7 == 0 {
								runtime.Gosched()
							}
						}
					}()
				}
				waitWGTimeout(t, &wg, 5*time.Second, "shared AfterFunc Stop/Reset race")
				tm.Stop()
				_ = fired.Load()
			})
		})
	}
}

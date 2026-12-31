package concurrency_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type cleanupRecord struct {
	id   int
	data [64]byte
}

type finalizerRecord struct {
	id   int
	data [64]byte
}

//go:noinline
func allocCleanupItem(id int, counter *atomic.Int64) {
	rec := &cleanupRecord{id: id}
	rec.data[0] = byte(id)
	runtime.AddCleanup(rec, func(c *atomic.Int64) {
		c.Add(1)
	}, counter)
}

//go:noinline
func allocFinalizerItem(id int, counter *atomic.Int64) {
	rec := &finalizerRecord{id: id}
	rec.data[0] = byte(id)
	runtime.SetFinalizer(rec, func(r *finalizerRecord) {
		counter.Add(1)
	})
}

func encodeFrame(seq uint32, payload []byte) []byte {
	frame := make([]byte, 8+len(payload)+4)
	binary.BigEndian.PutUint32(frame[0:4], seq)
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:8+len(payload)], payload)
	sum := crc32.ChecksumIEEE(frame[0 : 8+len(payload)])
	binary.BigEndian.PutUint32(frame[8+len(payload):], sum)
	return frame
}

func readFrame(r io.Reader) (uint32, []byte, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	seq := binary.BigEndian.Uint32(hdr[0:4])
	n := binary.BigEndian.Uint32(hdr[4:8])
	if n > 1<<16 {
		return 0, nil, fmt.Errorf("frame too large: %d", n)
	}
	body := make([]byte, n+4)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	payload := body[:n]
	gotCRC := binary.BigEndian.Uint32(body[n:])
	h := crc32.NewIEEE()
	_, _ = h.Write(hdr[:])
	_, _ = h.Write(payload)
	if h.Sum32() != gotCRC {
		return 0, nil, fmt.Errorf("crc mismatch seq=%d got=%x want=%x", seq, gotCRC, h.Sum32())
	}
	return seq, payload, nil
}

type loopbackEchoServer struct {
	ln      net.Listener
	wg      sync.WaitGroup
	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closing atomic.Bool
}

func startLoopbackEchoServer(t *testing.T, xorMask uint32, firstErr *atomic.Pointer[string]) *loopbackEchoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	s := &loopbackEchoServer{
		ln:    ln,
		conns: make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := s.ln.Accept()
			if err != nil {
				if s.closing.Load() || errors.Is(err, net.ErrClosed) {
					return
				}
				recordFirstErr(firstErr, "tcp accept failed: %v", err)
				return
			}
			s.mu.Lock()
			s.conns[conn] = struct{}{}
			s.mu.Unlock()
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer func() {
					s.mu.Lock()
					delete(s.conns, c)
					s.mu.Unlock()
					_ = c.Close()
				}()
				for {
					_ = c.SetDeadline(time.Now().Add(deadlineScale(8 * time.Second)))
					seq, payload, err := readFrame(c)
					if err != nil {
						if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || s.closing.Load() {
							return
						}
						recordFirstErr(firstErr, "tcp server readFrame failed: %v", err)
						return
					}
					if _, err := c.Write(encodeFrame(seq^xorMask, payload)); err != nil {
						if !s.closing.Load() && !errors.Is(err, net.ErrClosed) {
							recordFirstErr(firstErr, "tcp server write failed: %v", err)
						}
						return
					}
				}
			}(conn)
		}
	}()
	return s
}

func (s *loopbackEchoServer) addr() string { return s.ln.Addr().String() }

func (s *loopbackEchoServer) closeAndWait(t *testing.T, step string, diag func() string) {
	t.Helper()
	s.closing.Store(true)
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	waitWGTimeout(t, &s.wg, deadlineScale(5*time.Second), step, diag)
}

// TestL3_LoopbackTCPPoolTimersCleanupStackAndPprof simultaneously exercises
// loopback TCP echo with CRC checks, timer churn, AddCleanup/SetFinalizer
// reclamation under GC, runtime.Stack + runtime.Callers snapshots, and a short
// CPU pprof burst across multiple Ms.
func TestL3_LoopbackTCPPoolTimersCleanupStackAndPprof(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("loopback TCP sockets and pprof are not supported on wasm")
	}

	var (
		tcpEchoed      atomic.Int64
		timerFired     atomic.Int64
		timerStopped   atomic.Int64
		cleanupsFired  atomic.Int64
		finsFired      atomic.Int64
		stackSnapshots atomic.Int64
		callerFrames   atomic.Int64
		firstErr       atomic.Pointer[string]
	)

	diag := func() string {
		return fmt.Sprintf("tcp=%d timerF=%d timerS=%d clean=%d fin=%d stack=%d callers=%d",
			tcpEchoed.Load(), timerFired.Load(), timerStopped.Load(),
			cleanupsFired.Load(), finsFired.Load(), stackSnapshots.Load(), callerFrames.Load())
	}

	cancelWatchdog := requireDeadline(t, deadlineScale(15*time.Second), "L3_composite", diag)
	defer cancelWatchdog()

	// (a) Loopback TCP echo server.
	srv := startLoopbackEchoServer(t, 0x13579bdf, &firstErr)

	clients := stressScale(4, 3, 8)
	msgsPerClient := stressScale(24, 10, 80)
	timerWorkers := stressScale(3, 2, 6)
	timerOps := stressScale(80, 30, 300)
	cleanupTarget := stressScale(48, 20, 180)
	finTarget := stressScale(24, 12, 96)
	stackTarget := stressScale(16, 8, 50)

	var subWG sync.WaitGroup
	start := make(chan struct{})

	// Subsystem (a): concurrent TCP client pool.
	for c := 0; c < clients; c++ {
		subWG.Add(1)
		cid := c
		go func() {
			defer subWG.Done()
			<-start
			conn, err := net.DialTimeout("tcp", srv.addr(), deadlineScale(3*time.Second))
			if err != nil {
				recordFirstErr(&firstErr, "client %d dial failed: %v", cid, err)
				return
			}
			defer conn.Close()
			for m := 0; m < msgsPerClient; m++ {
				_ = conn.SetDeadline(time.Now().Add(deadlineScale(5 * time.Second)))
				seq := uint32(cid*10000 + m + 1)
				payload := []byte(fmt.Sprintf("l3-client-%d-msg-%d-payload", cid, m))
				frame := encodeFrame(seq, payload)
				if _, err := conn.Write(frame); err != nil {
					recordFirstErr(&firstErr, "client %d write msg %d failed: %v", cid, m, err)
					return
				}
				gotSeq, gotPayload, err := readFrame(conn)
				if err != nil {
					recordFirstErr(&firstErr, "client %d read msg %d failed: %v", cid, m, err)
					return
				}
				if gotSeq != (seq^0x13579bdf) || !bytes.Equal(gotPayload, payload) {
					recordFirstErr(&firstErr, "client %d echo mismatch msg %d: seq=%x payload=%q", cid, m, gotSeq, gotPayload)
					return
				}
				tcpEchoed.Add(1)
			}
		}()
	}

	// Subsystem (b): timer create/reset/stop churn with real expirations.
	for tw := 0; tw < timerWorkers; tw++ {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			<-start
			tm := time.NewTimer(time.Hour)
			defer tm.Stop()
			for i := 0; i < timerOps; i++ {
				if i%10 == 0 {
					tm.Reset(500 * time.Microsecond)
					<-tm.C
					timerFired.Add(1)
				} else {
					tm.Reset(time.Duration(10+i%50) * time.Millisecond)
					if tm.Stop() {
						timerStopped.Add(1)
					} else {
						select {
						case <-tm.C:
							timerFired.Add(1)
						default:
						}
					}
				}
				if i%8 == 0 {
					short := time.NewTimer(25 * time.Millisecond)
					if short.Stop() {
						timerStopped.Add(1)
					}
				}
			}
		}()
	}

	// Subsystem (c): AddCleanup and SetFinalizer allocation + concurrent GC.
	subWG.Add(1)
	go func() {
		defer subWG.Done()
		<-start
		for i := 0; i < cleanupTarget; i++ {
			allocCleanupItem(i, &cleanupsFired)
			if i < finTarget {
				allocFinalizerItem(i, &finsFired)
			}
			if i%8 == 7 {
				runtime.GC()
			}
		}
		for attempt := 0; attempt < 40; attempt++ {
			if cleanupsFired.Load() >= int64(cleanupTarget) && finsFired.Load() >= int64(finTarget) {
				break
			}
			runtime.GC()
			runtime.Gosched()
			tWait := time.NewTimer(5 * time.Millisecond)
			<-tWait.C
		}
	}()

	// Subsystem (d): concurrent runtime.Stack + runtime.Callers snapshots.
	subWG.Add(1)
	go func() {
		defer subWG.Done()
		<-start
		buf := make([]byte, 32<<10)
		var pcs [32]uintptr
		for i := 0; i < stackTarget; i++ {
			n := runtime.Stack(buf, true)
			if n <= 0 || !strings.Contains(string(buf[:n]), "goroutine ") {
				recordFirstErr(&firstErr, "invalid runtime.Stack snapshot len=%d", n)
				return
			}
			stackSnapshots.Add(1)

			nc := runtime.Callers(1, pcs[:])
			if nc <= 0 {
				recordFirstErr(&firstErr, "runtime.Callers returned %d", nc)
				return
			}
			frames := runtime.CallersFrames(pcs[:nc])
			var count int
			for {
				fr, more := frames.Next()
				if fr.PC != 0 {
					count++
				}
				if !more {
					break
				}
			}
			if count == 0 {
				recordFirstErr(&firstErr, "runtime.CallersFrames resolved zero frames")
				return
			}
			callerFrames.Add(int64(count))
			runtime.Gosched()
		}
	}()

	// Subsystem (e): short CPU pprof burst.
	var pprofBuf bytes.Buffer
	var pprofRan atomic.Bool
	if !isRaceEnabled() {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			<-start
			if err := pprof.StartCPUProfile(&pprofBuf); err != nil {
				recordFirstErr(&firstErr, "pprof.StartCPUProfile failed: %v", err)
				return
			}
			acc := uint64(0x1234567)
			deadline := time.Now().Add(40 * time.Millisecond)
			for i := 0; time.Now().Before(deadline); i++ {
				acc = spinMix(acc, 512)
				if i&7 == 7 {
					runtime.Gosched()
				}
			}
			_ = acc
			pprof.StopCPUProfile()
			pprofRan.Store(true)
		}()
	}

	close(start)
	waitWGTimeout(t, &subWG, deadlineScale(12*time.Second), "L3_subsystems", diag)

	// Shut down TCP server cleanly and join all server goroutines.
	srv.closeAndWait(t, "L3_tcp_server_shutdown", diag)

	checkFirstErr(t, &firstErr)

	wantTCP := int64(clients * msgsPerClient)
	if tcpEchoed.Load() != wantTCP {
		t.Fatalf("TCP echoed=%d want=%d (%s)", tcpEchoed.Load(), wantTCP, diag())
	}
	if timerFired.Load() == 0 || timerStopped.Load() == 0 {
		t.Fatalf("insufficient timer activity (%s)", diag())
	}
	if cleanupsFired.Load() != int64(cleanupTarget) || finsFired.Load() != int64(finTarget) {
		t.Fatalf("reclamation mismatch: cleanups=%d/%d finalizers=%d/%d (%s)",
			cleanupsFired.Load(), cleanupTarget, finsFired.Load(), finTarget, diag())
	}
	if stackSnapshots.Load() != int64(stackTarget) || callerFrames.Load() == 0 {
		t.Fatalf("stack/callers snapshot mismatch (%s)", diag())
	}
	if !isRaceEnabled() && (!pprofRan.Load() || pprofBuf.Len() == 0) {
		t.Fatalf("CPU profile burst produced empty output (ran=%t len=%d)", pprofRan.Load(), pprofBuf.Len())
	}
}

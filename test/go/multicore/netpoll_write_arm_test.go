package multicore

import (
	"bytes"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

// TestNetpollLazyWriteArmBackpressure exercises full write-side backpressure
// across lazy write-arming transitions (unarmed -> oneshot connect -> disarmed
// -> sticky armed on genuine EAGAIN) with multi-MB full-duplex TCP traffic.
func TestNetpollLazyWriteArmBackpressure(t *testing.T) {
	defer withGOMAXPROCS(4)()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	const totalBytes = 4 << 20 // 4 MiB exceeds kernel loopback send+recv buffers.
	const chunkSize = 32 << 10

	srvErr := make(chan error, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			srvErr <- aerr
			return
		}
		defer conn.Close()
		// Delay briefly so the client definitely saturates the send buffer
		// and hits genuine EAGAIN write-parking before draining starts.
		time.Sleep(15 * time.Millisecond)
		buf := make([]byte, chunkSize)
		var got int
		for got < totalBytes {
			n, rerr := conn.Read(buf)
			if n > 0 {
				for i := range n {
					want := byte((got + i) & 0xFF)
					if buf[i] != want {
						srvErr <- io.ErrUnexpectedEOF
						return
					}
				}
				got += n
			}
			if rerr != nil {
				if rerr == io.EOF && got == totalBytes {
					break
				}
				srvErr <- rerr
				return
			}
		}
		// Reply with an acknowledgment payload to exercise server write-arming too.
		ack := bytes.Repeat([]byte{0x5A}, 256<<10)
		if _, werr := conn.Write(ack); werr != nil {
			srvErr <- werr
			return
		}
		srvErr <- nil
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer client.Close()

	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	chunk := make([]byte, chunkSize)
	for off := 0; off < totalBytes; off += chunkSize {
		n := chunkSize
		if off+n > totalBytes {
			n = totalBytes - off
		}
		for i := range n {
			chunk[i] = byte((off + i) & 0xFF)
		}
		if _, werr := client.Write(chunk[:n]); werr != nil {
			t.Fatalf("client Write at %d: %v", off, werr)
		}
	}
	ack := make([]byte, 256<<10)
	if _, rerr := io.ReadFull(client, ack); rerr != nil {
		t.Fatalf("client ReadFull ack: %v", rerr)
	}
	for i, b := range ack {
		if b != 0x5A {
			t.Fatalf("ack mismatch at %d: got %#x want 0x5a", i, b)
		}
	}
	if serr := <-srvErr; serr != nil {
		t.Fatalf("server: %v", serr)
	}
}

// TestNetpollConcurrentCloseDeadlineRace stresses concurrent Read, Write,
// SetDeadline, and Close across multiple connections on 8 Ps to validate
// lock-free single-CAS parking, sharded waiter counters, and deadline timers.
func TestNetpollConcurrentCloseDeadlineRace(t *testing.T) {
	defer withGOMAXPROCS(8)()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	const conns = 16
	var wg sync.WaitGroup
	for range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			defer c.Close()
			buf := make([]byte, 64)
			for {
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Millisecond))
				n, rerr := c.Read(buf)
				if n > 0 {
					_, _ = c.Write(buf[:n])
				}
				if rerr != nil {
					if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
						continue
					}
					return
				}
			}
		}()
	}

	var clientWG sync.WaitGroup
	for idx := range conns {
		clientWG.Add(1)
		go func(id int) {
			defer clientWG.Done()
			c, derr := net.Dial("tcp", ln.Addr().String())
			if derr != nil {
				t.Errorf("Dial[%d]: %v", id, derr)
				return
			}
			var inner sync.WaitGroup
			inner.Add(3)
			go func() {
				defer inner.Done()
				buf := make([]byte, 64)
				for range 20 {
					_, rerr := c.Read(buf)
					if rerr != nil {
						if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
							continue
						}
						return
					}
				}
			}()
			go func() {
				defer inner.Done()
				msg := []byte("ping-race-test")
				for range 20 {
					if _, werr := c.Write(msg); werr != nil {
						return
					}
					time.Sleep(200 * time.Microsecond)
				}
			}()
			go func() {
				defer inner.Done()
				for i := range 10 {
					_ = c.SetReadDeadline(time.Now().Add(time.Duration(i+1) * 500 * time.Microsecond))
					_ = c.SetWriteDeadline(time.Now().Add(time.Duration(i+1) * 500 * time.Microsecond))
					time.Sleep(300 * time.Microsecond)
				}
				_ = c.Close()
			}()
			inner.Wait()
		}(idx)
	}
	clientWG.Wait()
	_ = ln.Close()
	wg.Wait()
}

// TestNetpollWriteOnlyPipe verifies pollable os.Pipe write-side blocking and
// SetWriteDeadline expiration (covering kqueue write-only fallback registration).
func TestNetpollWriteOnlyPipe(t *testing.T) {
	defer withGOMAXPROCS(4)()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	// Fill pipe buffer until a write blocks and expires on SetWriteDeadline.
	if err := w.SetWriteDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Skipf("pipe SetWriteDeadline unsupported: %v", err)
	}
	block := make([]byte, 64<<10)
	timedOut := false
	for range 64 {
		_, werr := w.Write(block)
		if werr != nil {
			if os.IsTimeout(werr) {
				timedOut = true
				break
			}
			t.Fatalf("pipe Write unexpected error: %v", werr)
		}
	}
	if !timedOut {
		t.Fatalf("expected pipe Write deadline timeout after filling buffer")
	}

	// Clear deadline, start reader, and ensure subsequent write unblocks cleanly.
	if err := w.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("clear SetWriteDeadline: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, cerr := io.Copy(io.Discard, r)
		done <- cerr
	}()
	if _, werr := w.Write([]byte("final-pipe-payload")); werr != nil {
		t.Fatalf("post-drain Write: %v", werr)
	}
	_ = w.Close()
	if cerr := <-done; cerr != nil {
		t.Fatalf("reader drain: %v", cerr)
	}
}

// TestTimerConcurrentResetStopDrain verifies Go 1.23+ stale-tick draining and
// zero deadlocks under concurrent Reset/Stop across 8 Ps.
func TestTimerConcurrentResetStopDrain(t *testing.T) {
	defer withGOMAXPROCS(8)()

	const workers = 8
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tm := time.NewTimer(time.Hour)
			defer tm.Stop()
			for i := range 200 {
				if (i & 3) == 0 {
					tm.Reset(20 * time.Microsecond)
					time.Sleep(100 * time.Microsecond)
					tm.Stop()
					select {
					case <-tm.C:
						t.Errorf("received stale tick after Stop")
						return
					default:
					}
				} else {
					tm.Reset(time.Hour)
				}
			}
		}()
	}
	wg.Wait()
}

// TestNetpollAndTimerHotPathZeroAlloc enforces 0 allocs/op on both warmed TCP
// echo round-trips and per-P Timer.Reset.
func TestNetpollAndTimerHotPathZeroAlloc(t *testing.T) {
	defer withGOMAXPROCS(2)()

	tm := time.NewTimer(time.Hour)
	defer tm.Stop()
	timerAllocs := testing.AllocsPerRun(500, func() {
		tm.Reset(time.Hour)
	})
	if timerAllocs != 0 {
		t.Fatalf("Timer.Reset allocs/op = %.1f, want 0", timerAllocs)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		c, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer c.Close()
		setTCPNoDelay(c)
		var buf [64]byte
		for {
			if _, rerr := io.ReadFull(c, buf[:]); rerr != nil {
				return
			}
			if _, werr := c.Write(buf[:]); werr != nil {
				return
			}
		}
	}()

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	setTCPNoDelay(c)
	var req, resp [64]byte
	// Warm up before counting allocations.
	for range 4 {
		if _, werr := c.Write(req[:]); werr != nil {
			t.Fatalf("warmup write: %v", werr)
		}
		if _, rerr := io.ReadFull(c, resp[:]); rerr != nil {
			t.Fatalf("warmup read: %v", rerr)
		}
	}
	netAllocs := testing.AllocsPerRun(200, func() {
		if _, werr := c.Write(req[:]); werr != nil {
			t.Fatalf("write: %v", werr)
		}
		if _, rerr := io.ReadFull(c, resp[:]); rerr != nil {
			t.Fatalf("read: %v", rerr)
		}
	})
	_ = c.Close()
	_ = ln.Close()
	<-srvDone
	if netAllocs != 0 {
		t.Fatalf("TCP echo allocs/op = %.1f, want 0", netAllocs)
	}
}

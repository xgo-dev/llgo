//go:build llgo && (darwin || linux) && !baremetal && go1.27 && !go1.28

package http_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestServerIdleKeepAliveOffloadAndShutdown(t *testing.T) {
	const numIdle = 120
	var closedCount atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "pong:"+r.URL.Path)
		}),
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateClosed {
				closedCount.Add(1)
			}
		},
	}
	go srv.Serve(ln)

	baseG := runtime.NumGoroutine()
	conns := make([]net.Conn, 0, numIdle)
	readers := make([]*bufio.Reader, 0, numIdle)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()

	for i := 0; i < numIdle; i++ {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, "GET /first HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("read first %d: %v", i, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		conns = append(conns, c)
		readers = append(readers, br)
	}

	// On LLGo, idle keep-alive connections offload to the shared kqueue/epoll
	// watcher after the hot-grace window (~150ms) instead of pinning one OS
	// thread per idle socket.
	deadline := time.Now().Add(1500 * time.Millisecond)
	var afterG int
	for time.Now().Before(deadline) {
		afterG = runtime.NumGoroutine()
		if afterG < baseG+40 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if afterG >= baseG+40 {
		t.Fatalf("expected idle keep-alive offload: goroutines=%d (baseline=%d, idleConns=%d)", afterG, baseG, numIdle)
	}

	// Wake 10 parked connections and verify they cleanly serve another request.
	for i := 0; i < 10; i++ {
		idx := i * 11
		if _, err := io.WriteString(conns[idx], "GET /second HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatalf("write second %d: %v", idx, err)
		}
		resp, err := http.ReadResponse(readers[idx], nil)
		if err != nil {
			t.Fatalf("read second %d: %v", idx, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "pong:/second" {
			t.Fatalf("second %d body=%q, want pong:/second", idx, string(body))
		}
	}

	// Graceful shutdown must close all idle parked connections promptly and fire StateClosed.
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	waitClose := time.Now().Add(1 * time.Second)
	for closedCount.Load() < numIdle && time.Now().Before(waitClose) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := closedCount.Load(); got != numIdle {
		t.Fatalf("StateClosed count = %d, want %d", got, numIdle)
	}
}

type observedTCPConn struct {
	*net.TCPConn
	idle      atomic.Bool
	polls     chan int
	idlePolls chan int
}

type observedRawConn struct {
	syscall.RawConn
	observe func(int)
}

func (c observedRawConn) Control(f func(uintptr)) error {
	fd := -1
	err := c.RawConn.Control(func(u uintptr) {
		fd = int(u)
		f(u)
	})
	if err == nil {
		c.observe(fd)
	}
	return err
}

func (c *observedTCPConn) SyscallConn() (syscall.RawConn, error) {
	rc, err := c.TCPConn.SyscallConn()
	if err != nil {
		return nil, err
	}
	return observedRawConn{rc, func(fd int) {
		ch := c.polls
		if c.idle.Load() {
			ch = c.idlePolls
		}
		select {
		case ch <- fd:
		default:
		}
	}}, nil
}

type observedTCPListener struct {
	*net.TCPListener
	accepted         chan *observedTCPConn
	acceptAfterFirst <-chan struct{}
	sawFirst         bool
}

func (ln *observedTCPListener) Accept() (net.Conn, error) {
	if ln.sawFirst && ln.acceptAfterFirst != nil {
		<-ln.acceptAfterFirst
	}
	conn, err := ln.AcceptTCP()
	if err != nil {
		return nil, err
	}
	ln.sawFirst = true
	observed := &observedTCPConn{TCPConn: conn, polls: make(chan int, 1), idlePolls: make(chan int, 1)}
	ln.accepted <- observed
	return observed, nil
}

func observeTCP(t *testing.T) *observedTCPListener {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return &observedTCPListener{TCPListener: ln, accepted: make(chan *observedTCPConn, 2)}
}

func awaitHTTPEvent[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
		var zero T
		return zero
	}
}

func TestServerCloseCancelsPolledRequest(t *testing.T) {
	ln := observeTCP(t)
	done := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(done)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	conn := awaitHTTPEvent(t, ln.accepted, "accepted connection")
	awaitHTTPEvent(t, conn.polls, "background poll registration")
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	awaitHTTPEvent(t, done, "request cancellation after Server.Close")
}

func TestServerIdleRetiresReusedFD(t *testing.T) {
	ln := observeTCP(t)
	allowAccept := make(chan struct{})
	ln.acceptAfterFirst = allowAccept
	openAcceptGate := sync.OnceFunc(func() { close(allowAccept) })
	closed := make(chan net.Conn, 2)
	srv := &http.Server{
		IdleTimeout: 450 * time.Millisecond,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
		ConnState: func(c net.Conn, state http.ConnState) {
			switch state {
			case http.StateIdle:
				c.(*observedTCPConn).idle.Store(true)
			case http.StateClosed:
				closed <- c
			}
		},
	}
	go srv.Serve(ln)
	defer func() {
		openAcceptGate()
		srv.Close()
	}()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(2 * time.Second))
		return c
	}
	warm := func(c net.Conn) (*observedTCPConn, int) {
		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		conn := awaitHTTPEvent(t, ln.accepted, "accepted connection")
		return conn, awaitHTTPEvent(t, conn.idlePolls, "idle poll registration")
	}
	first, fd1 := warm(dial())
	// Allocate the second client fd before closing the first server fd, so
	// Accept can reuse the server fd when the gate opens.
	secondClient := dial()
	first.Close()
	openAcceptGate()
	second, fd2 := warm(secondClient)
	if fd1 != fd2 {
		t.Skipf("kernel assigned different server fds (%d and %d)", fd1, fd2)
	}
	seen := make(map[net.Conn]bool, 2)
	for range 2 {
		seen[awaitHTTPEvent(t, closed, "StateClosed for a parked connection")] = true
	}
	if !seen[first] || !seen[second] {
		t.Fatalf("StateClosed callbacks: first=%t second=%t", seen[first], seen[second])
	}
}

func TestClientTransportRejectsUnsolicitedBufferedBytes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := accepted.Add(1)
			go func(conn net.Conn, id int32) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				io.Copy(io.Discard, req.Body)
				req.Body.Close()
				if id == 1 {
					// Append a fabricated unsolicited second response in the same
					// write so pc.br buffers it alongside the first response.
					_, _ = io.WriteString(conn,
						"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst"+
							"HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\npoison")
				} else {
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nsecond")
				}
			}(c, n)
		}
	}()

	tr := &http.Transport{MaxIdleConnsPerHost: 4}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	url := "http://" + ln.Addr().String() + "/"

	r1, err := client.Get(url)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	b1, err := io.ReadAll(r1.Body)
	r1.Body.Close()
	if err != nil || string(b1) != "first" {
		t.Fatalf("first body=%q err=%v", string(b1), err)
	}

	r2, err := client.Get(url)
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	b2, err := io.ReadAll(r2.Body)
	r2.Body.Close()
	if err != nil || string(b2) != "second" {
		t.Fatalf("second body=%q (want \"second\", not poisoned) err=%v", string(b2), err)
	}
	if got := accepted.Load(); got < 2 {
		t.Fatalf("expected second request to open a new connection, accepted=%d", got)
	}
}

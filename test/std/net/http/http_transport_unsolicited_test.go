//go:build llgo && (darwin || linux) && !baremetal && go1.27 && !go1.28

package http_test

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientTransportRejectsUnsolicitedBufferedBytes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	type connCloseResult struct {
		n   int
		err error
	}
	var accepted atomic.Int32
	conn1Closed := make(chan connCloseResult, 1)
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
					// Keep the socket open until Transport's readLoop detects the
					// unsolicited buffered bytes and closes the client side so
					// the second GET does not race ahead of readLoop's Peek(1).
					_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
					var scratch [1]byte
					rn, rerr := conn.Read(scratch[:])
					conn1Closed <- connCloseResult{n: rn, err: rerr}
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
	select {
	case res := <-conn1Closed:
		if res.n != 0 || res.err == nil || errors.Is(res.err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected Transport to close poisoned conn, got read=(%d, %v)", res.n, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Transport to close poisoned connection")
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

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWSAcceptKeyRFC6455Vector(t *testing.T) {
	// RFC 6455 Section 1.3 normative handshake vector.
	got := wsAcceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	want := "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if got != want {
		t.Fatalf("wsAcceptKey = %q, want %q", got, want)
	}
}

func TestWSHandshakeValidation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsAccept(w, r)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, msg, err := conn.ReadMessage(r.Context())
		if err == nil {
			_ = conn.WriteText(r.Context(), msg)
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name    string
		method  string
		headers map[string]string
		want    int
	}{
		{name: "wrong method", method: http.MethodPost, want: http.StatusMethodNotAllowed},
		{name: "missing upgrade", method: http.MethodGet, want: http.StatusBadRequest},
		{
			name:   "wrong version",
			method: http.MethodGet,
			headers: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "8",
				"Sec-WebSocket-Key":     "dGhlIHNhbXBsZSBub25jZQ==",
			},
			want: http.StatusUpgradeRequired,
		},
		{
			name:   "missing key",
			method: http.MethodGet,
			headers: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
			},
			want: http.StatusBadRequest,
		},
		{
			name:   "short key",
			method: http.MethodGet,
			headers: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     "c2hvcnQ=",
			},
			want: http.StatusBadRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestWSDialRejectsBadAcceptHash(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		_, _ = http.ReadRequest(br)
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: wronghash\r\n\r\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := wsDial(ctx, "ws://"+ln.Addr().String()+"/"); err == nil || !strings.Contains(err.Error(), "Accept mismatch") {
		t.Fatalf("wsDial bad accept hash = %v", err)
	}
}

func TestWSFrameSizesMaskingAndJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsAccept(w, r)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(1 << 20)
		for {
			op, data, err := conn.ReadMessage(r.Context())
			if err != nil {
				return
			}
			if err := conn.WriteFrame(r.Context(), op, data); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := wsDial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	client.SetReadLimit(1 << 20)

	// Exercise 0-byte, 7-bit (<126), 16-bit (126..65535), and 64-bit (>65535) payloads.
	for _, size := range []int{0, 1, 125, 126, 4096, 70000} {
		payload := bytes.Repeat([]byte("abc123"), size/6+1)[:size]
		if err := client.WriteText(ctx, payload); err != nil {
			t.Fatalf("WriteText(%d): %v", size, err)
		}
		op, got, err := client.ReadMessage(ctx)
		if err != nil {
			t.Fatalf("ReadMessage(%d): %v", size, err)
		}
		if op != wsOpText || !bytes.Equal(got, payload) {
			t.Fatalf("echo(%d): op=%d len=%d match=%v", size, op, len(got), bytes.Equal(got, payload))
		}
	}

	// JSON round-trip.
	type sample struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	want := sample{ID: 42, Name: "llgo-ws"}
	if err := client.WriteJSON(ctx, want); err != nil {
		t.Fatal(err)
	}
	var got sample
	if err := client.ReadJSON(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("JSON = %+v, want %+v", got, want)
	}
}

func TestWSFragmentationPingPongAndClose(t *testing.T) {
	received := make(chan []byte, 1)
	closedErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsAccept(w, r)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, msg, err := conn.ReadMessage(r.Context())
		if err != nil {
			return
		}
		received <- msg
		_, _, err = conn.ReadMessage(r.Context())
		closedErr <- err
	}))
	defer server.Close()

	// Connect raw TCP so we can send exact fragmented frames + interleaved ping.
	addr := strings.TrimPrefix(server.URL, "http://")
	rawConn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	_, err = fmt.Fprintf(rawConn, "GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", addr, key)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %v, %v", resp, err)
	}
	resp.Body.Close()

	writeMasked := func(fin bool, opcode byte, payload []byte) {
		t.Helper()
		b0 := opcode & 0x0f
		if fin {
			b0 |= 0x80
		}
		mask := [4]byte{0x12, 0x34, 0x56, 0x78}
		frame := []byte{b0, 0x80 | byte(len(payload)), mask[0], mask[1], mask[2], mask[3]}
		for i, b := range payload {
			frame = append(frame, b^mask[i&3])
		}
		if _, err := rawConn.Write(frame); err != nil {
			t.Fatal(err)
		}
	}

	// Send fragment 1 (FIN=0, Text), interleaved Ping (FIN=1, Ping), fragment 2 (FIN=1, Continuation).
	writeMasked(false, wsOpText, []byte("hello "))
	writeMasked(true, wsOpPing, []byte("heartbeat"))
	// Expect unmasked Pong echoing "heartbeat".
	var pongHdr [2]byte
	if _, err := io.ReadFull(br, pongHdr[:]); err != nil {
		t.Fatal(err)
	}
	if pongHdr[0] != (0x80|wsOpPong) || pongHdr[1] != byte(len("heartbeat")) {
		t.Fatalf("pong header = %x", pongHdr)
	}
	pongBody := make([]byte, len("heartbeat"))
	if _, err := io.ReadFull(br, pongBody); err != nil {
		t.Fatal(err)
	}
	if string(pongBody) != "heartbeat" {
		t.Fatalf("pong body = %q, want heartbeat", pongBody)
	}

	writeMasked(true, wsOpContinuation, []byte("world"))
	if got := string(<-received); got != "hello world" {
		t.Fatalf("reassembled fragment = %q, want %q", got, "hello world")
	}

	// Send Close frame (code 1000, "bye").
	closePayload := make([]byte, 2+len("bye"))
	binary.BigEndian.PutUint16(closePayload[:2], 1000)
	copy(closePayload[2:], "bye")
	writeMasked(true, wsOpClose, closePayload)

	err = <-closedErr
	var ce *wsCloseError
	if !errors.As(err, &ce) || ce.Code != 1000 || ce.Reason != "bye" {
		t.Fatalf("close err = %v, want code 1000 reason bye", err)
	}
}

func TestWSServerRejectsUnmaskedClientFrameAndReadLimit(t *testing.T) {
	errCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsAccept(w, r)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, _, err = conn.ReadMessage(r.Context())
		errCh <- err
	}))
	defer server.Close()

	addr := strings.TrimPrefix(server.URL, "http://")
	rawConn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	_, _ = fmt.Fprintf(rawConn, "GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", addr)
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// Unmasked text frame from client violates RFC 6455 Section 5.1.
	_, _ = rawConn.Write([]byte{0x81, 0x02, 'h', 'i'})
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "must be masked") {
		t.Fatalf("unmasked client frame err = %v", err)
	}

	// Read limit enforcement.
	limitErr := make(chan error, 1)
	limitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsAccept(w, r)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(16)
		_, _, err = conn.ReadMessage(r.Context())
		limitErr <- err
	}))
	defer limitSrv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := wsDial(ctx, "ws"+strings.TrimPrefix(limitSrv.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_ = c.WriteText(ctx, bytes.Repeat([]byte("a"), 32))
	if err := <-limitErr; err == nil || !strings.Contains(err.Error(), "exceeds read limit") {
		t.Fatalf("read limit err = %v", err)
	}
}

func TestWSConcurrentWritesAndClientPing(t *testing.T) {
	const workers = 8
	const perWorker = 10
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsAccept(w, r)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			op, data, err := conn.ReadMessage(r.Context())
			if err != nil {
				return
			}
			if err := conn.WriteFrame(r.Context(), op, data); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := wsDial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()

	if err := client.WritePing(ctx, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := client.WritePing(ctx, bytes.Repeat([]byte("x"), 126)); err == nil {
		t.Fatal("oversized ping accepted")
	}

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range perWorker {
				_ = client.WriteJSON(ctx, map[string]int{"w": id, "n": j})
			}
		}(i)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	for range workers * perWorker {
		var m map[string]int
		if err := client.ReadJSON(ctx, &m); err != nil {
			t.Fatalf("ReadJSON during concurrent writes: %v", err)
		}
	}
	<-done
	_ = client.WriteClose(ctx, 1000, "done")
}

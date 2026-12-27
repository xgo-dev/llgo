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
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xa

	wsDefaultReadLimit int64 = 32768
	wsMaxControlSize         = 125
)

// wsCloseError represents an RFC 6455 close frame received from the peer.
type wsCloseError struct {
	Code   uint16
	Reason string
}

func (e *wsCloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("websocket closed (%d)", e.Code)
	}
	return fmt.Sprintf("websocket closed (%d): %s", e.Code, e.Reason)
}

func wsAcceptKey(clientKey string) string {
	sum := sha1.Sum([]byte(clientKey + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerContainsToken(values []string, token string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// wsConn is a minimal RFC 6455 client/server WebSocket connection built purely
// on the Go standard library.
type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	bw        *bufio.Writer
	isClient  bool
	readLimit atomic.Int64
	readMu    sync.Mutex
	writeMu   sync.Mutex
	closeOnce sync.Once
	closed    atomic.Bool
}

func newWSConn(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, isClient bool) *wsConn {
	c := &wsConn{conn: conn, br: br, bw: bw, isClient: isClient}
	c.readLimit.Store(wsDefaultReadLimit)
	return c
}

func (c *wsConn) SetReadLimit(limit int64) {
	c.readLimit.Store(limit)
}

func (c *wsConn) CloseNow() error {
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		err = c.conn.Close()
	})
	return err
}

// wsAccept upgrades an incoming HTTP/1.1 request to an RFC 6455 WebSocket
// server connection using http.Hijacker.
func wsAccept(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "websocket requires GET", http.StatusMethodNotAllowed)
		return nil, errors.New("websocket handshake requires GET")
	}
	if !headerContainsToken(r.Header.Values("Connection"), "upgrade") ||
		!headerContainsToken(r.Header.Values("Upgrade"), "websocket") {
		http.Error(w, "missing websocket upgrade headers", http.StatusBadRequest)
		return nil, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported websocket version", http.StatusUpgradeRequired)
		return nil, errors.New("unsupported websocket version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 16 {
		http.Error(w, "invalid Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("invalid Sec-WebSocket-Key")
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijacking unsupported", http.StatusInternalServerError)
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	accept := wsAcceptKey(key)
	response := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(response); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return newWSConn(conn, rw.Reader, rw.Writer, false), nil
}

// wsDial establishes an RFC 6455 client WebSocket connection to rawURL.
func wsDial(ctx context.Context, rawURL string) (*wsConn, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse websocket URL: %w", err)
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return nil, fmt.Errorf("unsupported websocket scheme %q", parsed.Scheme)
	}
	host := parsed.Host
	if !strings.Contains(host, ":") || (strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]")) {
		if parsed.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	var conn net.Conn
	if parsed.Scheme == "wss" {
		dialer := &tls.Dialer{NetDialer: &net.Dialer{}}
		conn, err = dialer.DialContext(ctx, "tcp", host)
	} else {
		dialer := &net.Dialer{}
		conn, err = dialer.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, err
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		if !stop() && ctx.Err() != nil {
			_ = conn.Close()
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	var nonce [16]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	requestURI := parsed.RequestURI()
	if requestURI == "" {
		requestURI = "/"
	}
	reqText := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		requestURI, parsed.Host, key,
	)
	bw := bufio.NewWriter(conn)
	if _, err := bw.WriteString(reqText); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	br := bufio.NewReader(conn)
	dummyReq := &http.Request{Method: http.MethodGet}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: HTTP %d", resp.StatusCode)
	}
	if !headerContainsToken(resp.Header.Values("Connection"), "upgrade") ||
		!headerContainsToken(resp.Header.Values("Upgrade"), "websocket") {
		_ = conn.Close()
		return nil, errors.New("invalid websocket upgrade response headers")
	}
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != wsAcceptKey(key) {
		_ = conn.Close()
		return nil, errors.New("websocket Sec-WebSocket-Accept mismatch")
	}
	if !stop() {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("websocket handshake canceled")
	}
	_ = conn.SetDeadline(time.Time{})
	return newWSConn(conn, br, bw, true), nil
}

func xorMaskBytes(buf []byte, mask [4]byte, pos int64) {
	if len(buf) == 0 {
		return
	}
	shift := int(pos & 3)
	var key [4096]byte
	for i := range 4 {
		key[i] = mask[(shift+i)&3]
	}
	for filled := 4; filled < len(key) && filled < len(buf); filled *= 2 {
		copy(key[filled:], key[:filled])
	}
	for off := 0; off < len(buf); off += len(key) {
		end := min(off+len(key), len(buf))
		subtle.XORBytes(buf[off:end], buf[off:end], key[:end-off])
	}
}

func (c *wsConn) WriteFrame(ctx context.Context, opcode byte, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.CloseNow() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(deadline)
		defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()
	}

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	hdrLen := 2
	var maskBit byte
	if c.isClient {
		maskBit = 0x80
	}
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	var maskKey [4]byte
	if c.isClient {
		if _, err := io.ReadFull(rand.Reader, maskKey[:]); err != nil {
			return err
		}
		copy(hdr[hdrLen:hdrLen+4], maskKey[:])
		hdrLen += 4
	}
	if _, err := c.bw.Write(hdr[:hdrLen]); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if n > 0 {
		if c.isClient {
			var chunk [32768]byte
			for off := 0; off < n; off += len(chunk) {
				end := min(off+len(chunk), n)
				seg := chunk[:end-off]
				copy(seg, payload[off:end])
				xorMaskBytes(seg, maskKey, int64(off))
				if _, err := c.bw.Write(seg); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return err
				}
			}
		} else {
			if _, err := c.bw.Write(payload); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
		}
	}
	if err := c.bw.Flush(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func (c *wsConn) WriteText(ctx context.Context, payload []byte) error {
	return c.WriteFrame(ctx, wsOpText, payload)
}

func (c *wsConn) WritePing(ctx context.Context, payload []byte) error {
	if len(payload) > wsMaxControlSize {
		return errors.New("websocket ping payload exceeds 125 bytes")
	}
	return c.WriteFrame(ctx, wsOpPing, payload)
}

func (c *wsConn) WriteClose(ctx context.Context, code uint16, reason string) error {
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	if len(payload) > wsMaxControlSize {
		payload = payload[:wsMaxControlSize]
	}
	return c.WriteFrame(ctx, wsOpClose, payload)
}

func (c *wsConn) WriteJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteText(ctx, data)
}

type wsFrameHeader struct {
	fin     bool
	opcode  byte
	masked  bool
	length  int64
	maskKey [4]byte
}

func (c *wsConn) readFrameHeader() (wsFrameHeader, error) {
	var b [2]byte
	if _, err := io.ReadFull(c.br, b[:]); err != nil {
		return wsFrameHeader{}, err
	}
	if b[0]&0x70 != 0 {
		return wsFrameHeader{}, errors.New("websocket reserved bits must be zero")
	}
	h := wsFrameHeader{
		fin:    b[0]&0x80 != 0,
		opcode: b[0] & 0x0f,
		masked: b[1]&0x80 != 0,
	}
	if c.isClient && h.masked {
		return wsFrameHeader{}, errors.New("websocket server frame must not be masked")
	}
	if !c.isClient && !h.masked {
		return wsFrameHeader{}, errors.New("websocket client frame must be masked")
	}
	length := int64(b[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return wsFrameHeader{}, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return wsFrameHeader{}, err
		}
		raw := binary.BigEndian.Uint64(ext[:])
		if raw&(1<<63) != 0 {
			return wsFrameHeader{}, errors.New("websocket 64-bit length has MSB set")
		}
		length = int64(raw)
	}
	h.length = length
	if h.opcode >= 0x8 {
		if !h.fin {
			return wsFrameHeader{}, errors.New("websocket control frame must not be fragmented")
		}
		if h.length > wsMaxControlSize {
			return wsFrameHeader{}, errors.New("websocket control frame exceeds 125 bytes")
		}
	}
	if h.masked {
		if _, err := io.ReadFull(c.br, h.maskKey[:]); err != nil {
			return wsFrameHeader{}, err
		}
	}
	return h, nil
}

func (c *wsConn) handleControlFrame(ctx context.Context, h wsFrameHeader) error {
	payload := make([]byte, h.length)
	if h.length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return err
		}
		if h.masked {
			for i := range payload {
				payload[i] ^= h.maskKey[i&3]
			}
		}
	}
	switch h.opcode {
	case wsOpPing:
		_ = c.WriteFrame(ctx, wsOpPong, payload)
		return nil
	case wsOpPong:
		return nil
	case wsOpClose:
		code := uint16(1000)
		reason := ""
		if len(payload) >= 2 {
			code = binary.BigEndian.Uint16(payload[:2])
			reason = string(payload[2:])
		}
		_ = c.WriteFrame(ctx, wsOpClose, payload)
		_ = c.CloseNow()
		return &wsCloseError{Code: code, Reason: reason}
	default:
		return fmt.Errorf("unsupported websocket control opcode 0x%x", h.opcode)
	}
}

// ReadMessage reads a complete (possibly fragmented) WebSocket data message,
// automatically replying to interleaved Ping/Close control frames.
func (c *wsConn) ReadMessage(ctx context.Context) (byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.CloseNow() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetReadDeadline(deadline)
		defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	}

	limit := c.readLimit.Load()
	var msgOp byte
	var message []byte
	for {
		h, err := c.readFrameHeader()
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			return 0, nil, err
		}
		if h.opcode >= 0x8 {
			if err := c.handleControlFrame(ctx, h); err != nil {
				return 0, nil, err
			}
			continue
		}
		if msgOp == 0 {
			if h.opcode != wsOpText && h.opcode != wsOpBinary {
				return 0, nil, fmt.Errorf("unexpected websocket data opcode 0x%x", h.opcode)
			}
			msgOp = h.opcode
		} else if h.opcode != wsOpContinuation {
			return 0, nil, fmt.Errorf("expected websocket continuation frame, got 0x%x", h.opcode)
		}
		if limit > 0 && int64(len(message))+h.length > limit {
			_ = c.CloseNow()
			return 0, nil, fmt.Errorf("websocket message exceeds read limit %d", limit)
		}
		if h.length > 0 {
			chunk := make([]byte, h.length)
			if _, err := io.ReadFull(c.br, chunk); err != nil {
				if ctx.Err() != nil {
					return 0, nil, ctx.Err()
				}
				return 0, nil, err
			}
			if h.masked {
				xorMaskBytes(chunk, h.maskKey, 0)
			}
			message = append(message, chunk...)
		}
		if h.fin {
			return msgOp, message, nil
		}
	}
}

func (c *wsConn) ReadJSON(ctx context.Context, v any) error {
	_, payload, err := c.ReadMessage(ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, v)
}

// ReadFrameStream returns a streaming reader over the next data frame payload.
// Callers must drain the returned io.Reader before reading another message.
func (c *wsConn) ReadFrameStream(ctx context.Context) (byte, io.Reader, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	c.readMu.Lock()
	stop := context.AfterFunc(ctx, func() { _ = c.CloseNow() })
	for {
		h, err := c.readFrameHeader()
		if err != nil {
			stop()
			c.readMu.Unlock()
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			return 0, nil, err
		}
		if h.opcode >= 0x8 {
			if err := c.handleControlFrame(ctx, h); err != nil {
				stop()
				c.readMu.Unlock()
				return 0, nil, err
			}
			continue
		}
		limit := c.readLimit.Load()
		if limit > 0 && h.length > limit {
			stop()
			c.readMu.Unlock()
			_ = c.CloseNow()
			return 0, nil, fmt.Errorf("websocket frame exceeds read limit %d", limit)
		}
		return h.opcode, &wsStreamReader{
			conn:    c,
			rem:     h.length,
			masked:  h.masked,
			maskKey: h.maskKey,
			stop:    stop,
		}, nil
	}
}

type wsStreamReader struct {
	conn    *wsConn
	rem     int64
	pos     int64
	masked  bool
	maskKey [4]byte
	stop    func() bool
	done    bool
}

func (r *wsStreamReader) finish() {
	if !r.done {
		r.done = true
		r.stop()
		r.conn.readMu.Unlock()
	}
}

func (r *wsStreamReader) Read(p []byte) (int, error) {
	if r.rem <= 0 {
		r.finish()
		return 0, io.EOF
	}
	if int64(len(p)) > r.rem {
		p = p[:r.rem]
	}
	n, err := r.conn.br.Read(p)
	if r.masked && n > 0 {
		xorMaskBytes(p[:n], r.maskKey, r.pos)
	}
	r.pos += int64(n)
	r.rem -= int64(n)
	if r.rem <= 0 || err != nil {
		r.finish()
	}
	return n, err
}

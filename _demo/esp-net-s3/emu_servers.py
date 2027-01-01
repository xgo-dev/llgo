#!/usr/bin/env python3
"""Local host services for the esp-net-s3 emulator probe.

The emulator's user-mode network maps firmware gateway 192.168.4.1 to host
127.0.0.1, so these servers listen on loopback only: TCP/UDP echo, a
WebSocket echo, and a TLS HTTP endpoint using the certificate passed on the
command line (generated per test run by the caller).
"""
import argparse
import base64
import hashlib
import signal
import socket
import ssl
import struct
import threading
import time


def serve_tcp():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("127.0.0.1", 18080))
    s.listen(5)
    while True:
        c, _ = s.accept()

        def handle(conn):
            try:
                while True:
                    d = conn.recv(4096)
                    if not d:
                        break
                    conn.sendall(d)
            finally:
                conn.close()

        threading.Thread(target=handle, args=(c,), daemon=True).start()


def serve_udp():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("127.0.0.1", 18081))
    while True:
        d, a = s.recvfrom(4096)
        s.sendto(d, a)


def ws_handle(c):
    try:
        data = b""
        while b"\r\n\r\n" not in data:
            x = c.recv(4096)
            if not x:
                return
            data += x
        head = data.split(b"\r\n\r\n", 1)[0].decode("latin1")
        key = ""
        for line in head.split("\r\n"):
            if line.lower().startswith("sec-websocket-key:"):
                key = line.split(":", 1)[1].strip()
        acc = base64.b64encode(
            hashlib.sha1(
                (key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()
            ).digest()
        ).decode()
        c.sendall(
            (
                "HTTP/1.1 101 Switching Protocols\r\n"
                "Upgrade: websocket\r\n"
                "Connection: Upgrade\r\n"
                "Sec-WebSocket-Accept: " + acc + "\r\n\r\n"
            ).encode()
        )
        while True:
            hdr = c.recv(2)
            if len(hdr) < 2:
                break
            b1, b2 = hdr
            opcode = b1 & 0x0F
            ln = b2 & 0x7F
            if ln == 126:
                ln = struct.unpack(">H", c.recv(2))[0]
            elif ln == 127:
                ln = struct.unpack(">Q", c.recv(8))[0]
            mask = c.recv(4) if b2 & 0x80 else b""
            payload = b""
            while len(payload) < ln:
                chunk = c.recv(ln - len(payload))
                if not chunk:
                    break
                payload += chunk
            if mask:
                payload = bytes(payload[i] ^ mask[i % 4] for i in range(len(payload)))
            if opcode == 8:
                break
            if opcode == 9:
                out = bytes([0x8A, len(payload)]) + payload
            else:
                out = bytes([0x81, len(payload)]) + payload
            c.sendall(out)
    finally:
        c.close()


def serve_ws():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("127.0.0.1", 18082))
    s.listen(5)
    while True:
        c, _ = s.accept()
        threading.Thread(target=ws_handle, args=(c,), daemon=True).start()


def serve_tls(cert, key):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(cert, key)
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("127.0.0.1", 18443))
    s.listen(5)
    while True:
        c, _ = s.accept()

        def handle(conn):
            try:
                with ctx.wrap_socket(conn, server_side=True) as t:
                    t.recv(4096)
                    t.sendall(b"HTTP/1.0 200 OK\r\nContent-Length: 6\r\n\r\nhello\n")
            except Exception:
                pass
            finally:
                try:
                    conn.close()
                except OSError:
                    pass

        threading.Thread(target=handle, args=(c,), daemon=True).start()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--cert", required=True)
    ap.add_argument("--key", required=True)
    args = ap.parse_args()

    stop = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    signal.signal(signal.SIGINT, lambda *_: stop.set())
    for fn in (serve_tcp, serve_udp, serve_ws):
        threading.Thread(target=fn, daemon=True).start()
    threading.Thread(target=serve_tls, args=(args.cert, args.key), daemon=True).start()
    print("servers ready", flush=True)
    while not stop.is_set():
        time.sleep(0.2)


if __name__ == "__main__":
    main()

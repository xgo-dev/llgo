package multicore

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
)

func runTCPEchoWorkers(b *testing.B, procs, conns, payloadSize int) {
	defer withGOMAXPROCS(procs)()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("net.Listen: %v", err)
	}
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			setTCPNoDelay(c)
			srvWG.Add(1)
			go func(conn net.Conn) {
				defer srvWG.Done()
				defer conn.Close()
				buf := make([]byte, payloadSize)
				for {
					if _, rerr := io.ReadFull(conn, buf); rerr != nil {
						return
					}
					buf[0] ^= 0x5A
					if _, werr := conn.Write(buf); werr != nil {
						return
					}
				}
			}(c)
		}
	}()

	addr := ln.Addr().String()
	clients := make([]net.Conn, conns)
	for i := range conns {
		c, derr := net.Dial("tcp", addr)
		if derr != nil {
			for j := range i {
				_ = clients[j].Close()
			}
			_ = ln.Close()
			srvWG.Wait()
			b.Fatalf("net.Dial[%d]: %v", i, derr)
		}
		setTCPNoDelay(c)
		clients[i] = c
	}
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
		_ = ln.Close()
		srvWG.Wait()
	}()

	// Warm up every connection so server goroutines are parked on netpoll.
	warmReq := make([]byte, payloadSize)
	warmResp := make([]byte, payloadSize)
	for i, c := range clients {
		warmReq[0] = byte(i + 1)
		if _, werr := c.Write(warmReq); werr != nil {
			b.Fatalf("warmup write: %v", werr)
		}
		if _, rerr := io.ReadFull(c, warmResp); rerr != nil {
			b.Fatalf("warmup read: %v", rerr)
		}
		if warmResp[0] != warmReq[0]^0x5A {
			b.Fatalf("warmup echo mismatch")
		}
	}

	b.ReportAllocs()
	b.SetBytes(int64(payloadSize * 2))

	if conns == 1 {
		req := make([]byte, payloadSize)
		resp := make([]byte, payloadSize)
		for i := range req {
			req[i] = byte(i*17 + 3)
		}
		var acc uint64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req[0] = byte(i)
			if _, werr := clients[0].Write(req); werr != nil {
				b.Fatalf("write: %v", werr)
			}
			if _, rerr := io.ReadFull(clients[0], resp); rerr != nil {
				b.Fatalf("read: %v", rerr)
			}
			acc += uint64(resp[0])
		}
		b.StopTimer()
		schedBenchSink.Add(acc)
		if b.N > 0 && b.Elapsed() > 0 {
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/1e3, "us/op")
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
		}
		return
	}

	base := b.N / conns
	rem := b.N % conns
	var wg sync.WaitGroup
	errCh := make(chan error, conns)

	b.ResetTimer()
	for idx := range conns {
		iters := base
		if idx < rem {
			iters++
		}
		if iters == 0 {
			continue
		}
		wg.Add(1)
		conn := clients[idx]
		id := idx
		go func() {
			defer wg.Done()
			req := make([]byte, payloadSize)
			resp := make([]byte, payloadSize)
			for j := range req {
				req[j] = byte(id*13 + j)
			}
			var acc uint64
			for r := range iters {
				req[0] = byte(r)
				if _, werr := conn.Write(req); werr != nil {
					errCh <- werr
					return
				}
				if _, rerr := io.ReadFull(conn, resp); rerr != nil {
					errCh <- rerr
					return
				}
				acc += uint64(resp[0])
			}
			schedBenchSink.Add(acc)
		}()
	}
	wg.Wait()
	b.StopTimer()

	close(errCh)
	for e := range errCh {
		b.Fatalf("echo worker: %v", e)
	}
	if b.N > 0 && b.Elapsed() > 0 {
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
	}
}

func BenchmarkNetpollTCPRTT_Procs2(b *testing.B) {
	runTCPEchoWorkers(b, 2, 1, 64)
}

func BenchmarkNetpollTCPEcho_Procs8_8Conn_64B(b *testing.B) {
	runTCPEchoWorkers(b, 8, 8, 64)
}

func BenchmarkNetpollTCPEcho_Procs8_32Conn_64B(b *testing.B) {
	runTCPEchoWorkers(b, 8, 32, 64)
}

func BenchmarkNetpollTCPEcho_Procs8_8Conn_4KB(b *testing.B) {
	runTCPEchoWorkers(b, 8, 8, 4096)
}

func BenchmarkNetpollTCPEcho_Procs8_8Conn_32KB(b *testing.B) {
	runTCPEchoWorkers(b, 8, 8, 32768)
}

type netpollJSONResp struct {
	ID      int    `json:"id"`
	Message string `json:"message"`
	OK      bool   `json:"ok"`
}

func BenchmarkNetpollHTTPJSON_Procs8(b *testing.B) {
	defer withGOMAXPROCS(8)()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("net.Listen: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(netpollJSONResp{
			ID:      42,
			Message: "hello-netpoll",
			OK:      true,
		})
	})
	srv := &http.Server{Handler: mux}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.Serve(ln)
	}()
	defer func() {
		_ = srv.Close()
		<-srvDone
	}()

	const workers = 8
	tr := &http.Transport{
		MaxIdleConns:        workers * 2,
		MaxIdleConnsPerHost: workers * 2,
		MaxConnsPerHost:     workers * 2,
		DisableCompression:  true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	url := "http://" + ln.Addr().String() + "/json"

	// Warm up keep-alive pool.
	for range workers {
		resp, gerr := client.Get(url)
		if gerr != nil {
			b.Fatalf("warmup GET: %v", gerr)
		}
		var out netpollJSONResp
		_ = json.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if !out.OK {
			b.Fatalf("warmup invalid response: %+v", out)
		}
	}

	base := b.N / workers
	rem := b.N % workers
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	b.ReportAllocs()
	b.ResetTimer()
	for idx := range workers {
		iters := base
		if idx < rem {
			iters++
		}
		if iters == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var acc uint64
			var out netpollJSONResp
			for range iters {
				resp, gerr := client.Get(url)
				if gerr != nil {
					errCh <- gerr
					return
				}
				derr := json.NewDecoder(resp.Body).Decode(&out)
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if derr != nil {
					errCh <- derr
					return
				}
				acc += uint64(out.ID)
			}
			schedBenchSink.Add(acc)
		}()
	}
	wg.Wait()
	b.StopTimer()

	close(errCh)
	for e := range errCh {
		b.Fatalf("http worker: %v", e)
	}
	if b.N > 0 && b.Elapsed() > 0 {
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
	}
}

func BenchmarkNetpollFanout_Procs8_64Conn(b *testing.B) {
	defer withGOMAXPROCS(8)()
	const conns = 64

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("net.Listen: %v", err)
	}
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			setTCPNoDelay(c)
			srvWG.Add(1)
			go func(conn net.Conn) {
				defer srvWG.Done()
				defer conn.Close()
				var buf [8]byte
				for {
					if _, rerr := io.ReadFull(conn, buf[:]); rerr != nil {
						return
					}
					buf[0] ^= 0xA5
					if _, werr := conn.Write(buf[:]); werr != nil {
						return
					}
				}
			}(c)
		}
	}()

	addr := ln.Addr().String()
	clients := make([]net.Conn, conns)
	for i := range conns {
		c, derr := net.Dial("tcp", addr)
		if derr != nil {
			for j := range i {
				_ = clients[j].Close()
			}
			_ = ln.Close()
			srvWG.Wait()
			b.Fatalf("net.Dial[%d]: %v", i, derr)
		}
		setTCPNoDelay(c)
		clients[i] = c
	}
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
		_ = ln.Close()
		srvWG.Wait()
	}()

	var req, resp [8]byte
	for i := range conns {
		req[0] = byte(i)
		if _, werr := clients[i].Write(req[:]); werr != nil {
			b.Fatalf("warmup write: %v", werr)
		}
		if _, rerr := io.ReadFull(clients[i], resp[:]); rerr != nil {
			b.Fatalf("warmup read: %v", rerr)
		}
	}
	// Let all 64 server goroutines settle on kqueue/epoll read waits.
	time.Sleep(2 * time.Millisecond)

	var acc uint64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req[0] = byte(i)
		for c := range conns {
			if _, werr := clients[c].Write(req[:]); werr != nil {
				b.Fatalf("fanout write[%d]: %v", c, werr)
			}
		}
		for c := range conns {
			if _, rerr := io.ReadFull(clients[c], resp[:]); rerr != nil {
				b.Fatalf("fanout read[%d]: %v", c, rerr)
			}
			acc += uint64(resp[0])
		}
	}
	b.StopTimer()
	schedBenchSink.Add(acc)
	if b.N > 0 && b.Elapsed() > 0 {
		nsPerBurst := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
		b.ReportMetric(nsPerBurst/float64(conns), "ns/conn")
	}
}

func TestNetpollPerfSanity(t *testing.T) {
	orig := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(orig)
	conn, cleanup := dialLoopbackEcho(t)
	defer cleanup()
	var req, resp [schedTCPEchoPayloadSz]byte
	req[0] = 0x2A
	echoRoundTrip(t, conn, &req, &resp)
}

// Command esp-http-c3 is a build/boot probe of the stdlib net/http package on
// the ESP32-C3 bare-metal flash (XIP) profile. It brings up a WiFi STA link
// (DHCP), serves /json on :8080, and then runs the loopback, LAN-IP and
// example.com HTTP client gates; the heap lines show how each gate fits in
// the current C3 SRAM budget.
//
// Build (flash profile). The 6 KiB goroutine stack is what fits twelve
// stacks (one 12 KiB main slot + eleven 6 KiB singles) into the 80 KiB C3
// fiber arena; -tags wifiarena48k shrinks the WiFi blob arena to 48 KiB.
//
//	llgo build -target esp32c3-flash -goroutine-stack-size 6144 -tags wifiarena48k -obin -o app.bin .
//
// Copy creds_local.go.example to creds_local.go (gitignored) to set the AP
// credentials.
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

// heapStats is package-level so ReadMemStats does not heap-allocate the 5.8 KiB
// MemStats object: llgo has no escape summary for the patched
// runtime.ReadMemStats, so a local MemStats escapes as a 362-block allocation
// that can OOM the fragmented C3 heap between the loopback and LAN gates.
var heapStats runtime.MemStats

// heapLine reports the Go heap after a stage: HeapAlloc is the live set the
// collector could not reclaim, Sys the window it has to work with. On the C3
// the window is the whole GC budget, so the line is the diagnostic for how
// close a stage runs to it.
func heapLine(tag string) {
	runtime.ReadMemStats(&heapStats)
	println("heap", tag, int(heapStats.HeapAlloc), "/", int(heapStats.Sys),
		"arenaFree", int(wifi.HeapFree()), "arenaMin", int(wifi.HeapMin()))
}

// closeIdleConns drops the keep-alive connection the previous gate left in
// the client transport. On the C3 the transport's idle connection holds two
// 4 KiB bufio buffers, and the heap cannot hold two gates' worth at once.
func closeIdleConns() {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func main() {
	defer wifi.Finish()
	println("esp-http-c3: stdlib net/http (client + server)")
	heapLine("boot")

	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	staSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	_, _ = staSub.Next(5000)
	staSub.Close()

	if wifiSSID == "" {
		println("NO creds_local.go — stop after wifi start")
		return
	}

	gotIP := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIP.Close()
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		println("FAIL wifi.Connect:", err.Error())
		return
	}
	var ip uint32
	for attempt := 0; attempt < 3 && ip == 0; attempt++ {
		ev, err := gotIP.Next(15000)
		if err != nil {
			println("FAIL wait EvGotIP:", err.Error())
			return
		}
		if ev.Kind == wifi.EvGotIP {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			println("disconnected, retrying, reason=", ev.Aux)
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("FAIL no IP")
		return
	}
	boardIP := wifi.IPString(ip)
	println("IP:", boardIP)
	heapLine("wifi up")

	// HTTP server: a JSON endpoint for the host curl. served signals the
	// first request the server handles, so the host gate below can report
	// the round trip without a client on the board.
	served := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"msg\":\"hello from esp32c3 net/http\",\"path\":%q}", r.URL.Path)
		select {
		case served <- r.URL.Path:
		default:
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "esp32c3 net/http server, try /json\n")
		select {
		case served <- r.URL.Path:
		default:
		}
	})
	// Listen before starting the serve loop so the loopback client below can
	// dial a bound socket (a goroutine that both listens and serves races the
	// client's connect).
	ln, err := net.Listen("tcp", ":8080")
	if err != nil {
		println("FAIL net.Listen :8080:", err.Error())
		return
	}
	serverDone := make(chan struct{})
	go func() {
		if err := http.Serve(ln, mux); err != nil {
			println("FAIL http.Serve:", err.Error())
		}
		close(serverDone)
	}()
	println("HTTP server listening on :8080")
	heapLine("serving")

	// Server gate: wait for the host curl (the smallest possible request
	// path: accept + one handler call). The C3 heap is the scarce resource,
	// so the server is exercised before the client gates allocate a second
	// HTTP stack on the same heap.
	println("curl http://" + boardIP + ":8080/json")
	select {
	case path := <-served:
		println("HTTP server served", path)
		heapLine("served")
	case <-time.After(45 * time.Second):
		println("HTTP server: no host request within 45s")
	}

	// Client gate 1: loopback HTTP (no internet needed).
	resp, err := http.Get("http://127.0.0.1:8080/json")
	if err != nil {
		println("FAIL http.Get loopback:", err.Error())
		return
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	closeIdleConns()
	println("HTTP loopback:", resp.Status, len(body), string(body))
	heapLine("loopback")

	// Client gate 2: reach the same server through the station interface.
	resp, err = http.Get("http://" + boardIP + ":8080/json")
	if err != nil {
		println("FAIL http.Get LAN IP:", err.Error())
		return
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	println("HTTP LAN IP:", resp.Status, len(body))
	heapLine("lan")
	closeIdleConns()

	// Client gate 3: plain HTTP to the internet.
	resp, err = http.Get("http://example.com/")
	if err != nil {
		println("FAIL http.Get http://example.com/:", err.Error())
		return
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	println("HTTP client example.com:", resp.Status, len(body))

	select {
	case <-serverDone:
		println("FAIL HTTP server exited")
		return
	default:
	}

	// Keep serving for a second host curl.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(1000 * time.Millisecond)
	}
	println("esp-http-c3: done")
}

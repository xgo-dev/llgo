// Command esp-http-s3 verifies the stdlib net/http package on the ESP32-S3
// bare-metal PSRAM profile: a WiFi STA link (DHCP), an HTTP server on :8080
// that answers a JSON endpoint for a host curl, and an HTTP client request
// (board → own server loopback, then board → the internet).
//
// Build (PSRAM profile):
//
//	llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
//
// Copy creds_local.go.example to creds_local.go (gitignored) to set the AP
// credentials.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("esp-http-s3: stdlib net/http (client + server)")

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

	// HTTP server: a JSON endpoint for the host curl.
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"msg":  "hello from esp32s3 net/http",
			"path": r.URL.Path,
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "esp32s3 net/http server, try /json\n")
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

	// Client gate 1: loopback HTTP (no internet needed).
	resp, err := http.Get("http://127.0.0.1:8080/json")
	if err != nil {
		println("FAIL http.Get loopback:", err.Error())
		return
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	println("HTTP loopback:", resp.Status, len(body), string(body))

	// Client gate 2: reach the same server through the station interface.
	resp, err = http.Get("http://" + boardIP + ":8080/json")
	if err != nil {
		println("FAIL http.Get LAN IP:", err.Error())
		return
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	println("HTTP LAN IP:", resp.Status, len(body))

	// Client gate 3: plain HTTP to the internet.
	resp, err = http.Get("http://example.com/")
	if err != nil {
		println("FAIL http.Get http://example.com/:", err.Error())
		return
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	println("HTTP client example.com:", resp.Status, len(body))

	println("curl http://" + boardIP + ":8080/json")
	select {
	case <-serverDone:
		println("FAIL HTTP server exited")
		return
	default:
	}

	// Keep serving for the host curl.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(1000 * time.Millisecond)
	}
	println("esp-http-s3: done")
}

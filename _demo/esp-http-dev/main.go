package main

import (
	"fmt"
	"io"
	"net/http"
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const peerURL = "http://192.168.1.101:18081/"

func main() {
	println("http-dev: start")
	if err := wifi.Setup(); err != nil {
		println("http-dev: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("http-dev: events failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("http-dev: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("http-dev: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("http-dev: start failed:", err.Error())
		return
	}
	events := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("http-dev: connect failed:", err.Error())
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	for time.Now().Before(deadline) {
		ev, err := events.Next(1000)
		if err != nil {
			continue
		}
		if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			println("http-dev: disconnected reason", ev.Aux)
			return
		}
	}
	if ip == 0 {
		println("http-dev: no ip")
		return
	}
	println("http-dev: ip", wifi.IPString(ip))

	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "hello-from-c3\n")
		})
		if err := http.ListenAndServe(":8080", mux); err != nil {
			println("http-dev: server:", err.Error())
		}
	}()
	time.Sleep(100 * time.Millisecond)

	resp, err := http.Get(peerURL)
	if err != nil {
		println("http-dev: GET failed:", err.Error())
	} else {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		println("http-dev: GET status", resp.StatusCode, "body", string(body))
	}
	for i := 0; i < 20; i++ {
		time.Sleep(time.Second)
	}
	println("http-dev: DONE")
}

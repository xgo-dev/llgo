// Command esp-net-s3 verifies the shared network-layer packages on the
// ESP32-S3 bare-metal profile: WiFi STA link (DHCP), SNTP time sync into
// pkg/esp/wallclock, and a WebSocket handshake + echo over pkg/esp/ws.
//
// Build (PSRAM profile):
//
//	llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
//
// Copy creds_local.go.example to creds_local.go (gitignored) to set the AP
// credentials and the optional WebSocket echo endpoint.
package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/sntp"
	"github.com/xgo-dev/llgo/pkg/esp/wallclock"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
	"github.com/xgo-dev/llgo/pkg/esp/ws"
)

func main() {
	defer wifi.Finish()
	println("esp-net-s3: wifi + sntp + wallclock + ws")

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

	aps, err := wifi.Scan(wifi.ScanOptions{Max: 16, TimeoutMs: 12000})
	if err != nil {
		println("FAIL wifi.Scan:", err.Error())
		return
	}
	println("scan count:", len(aps))

	if wifiSSID == "" {
		println("NO creds - stop after scan")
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
	println("IP:", wifi.IPString(ip))
	println("NETIF stats:", lwip.StatsLine())

	// Gate 1: SNTP time sync into the wall clock.
	sec, err := sntp.Sync(sntpServer, 5000, 3)
	if err != nil {
		println("FAIL sntp.Sync:", err.Error())
	} else {
		println("SNTP unix:", sec, "anchored:", wallclock.Valid())
		if n, ok := wallclock.Now(); ok {
			println("wallclock now:", n, "consistent:", n != 0 && absDiff(n, sec) <= 2)
		}
		println("time.Now year:", time.Now().Year())
	}

	// Gate 2: WebSocket handshake + text echo over pkg/esp/net.
	if wsAddr == "" {
		println("NO wsAddr - skip WebSocket gate")
	} else {
		wsGate()
	}

	println("esp-net-s3: done")
}

func wsGate() {
	host, portStr := wsAddr, "80"
	if i := strings.LastIndexByte(wsAddr, ':'); i >= 0 {
		host = wsAddr[:i]
		portStr = wsAddr[i+1:]
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		println("FAIL wsAddr port:", portStr)
		return
	}
	wsIP, err := net.Resolve(host)
	if err != nil {
		println("FAIL resolve ws host:", err.Error())
		return
	}
	c, err := net.Dial(wsIP, uint16(port), 5000)
	if err != nil {
		println("FAIL ws dial:", err.Error())
		return
	}
	ws.Seed(uint64(time.Now().UnixNano()))
	w, err := ws.HandshakeURL(c, wsAddr, wsPath, 5000)
	if err != nil {
		println("FAIL ws handshake:", err.Error())
		return
	}
	println("WS handshake ok")
	if _, err := w.WriteMessage([]byte("hello from esp32s3"), ws.OpText); err != nil {
		println("FAIL ws write:", err.Error())
		w.Close(1000)
		return
	}
	buf := make([]byte, 256)
	n, err := w.ReadMessage(buf)
	if err != nil {
		println("FAIL ws read:", err.Error())
		w.Close(1000)
		return
	}
	println("WS echo:", string(buf[:n]), "opcode:", int(w.LastOpcode()))
	if err := w.Close(1000); err != nil {
		println("FAIL ws close:", err.Error())
		return
	}
	println("WS PASS")
}

func absDiff(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

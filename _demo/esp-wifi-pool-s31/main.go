// Bare-metal ESP32-S31 SRAM pool stress probe (the xiaozhi shape): bring up
// WiFi STA, associate, then loop scan + TCP churn rounds while driving the
// blob's malloc_internal TX-eb pattern through wifi.SramProbe. Each round
// prints the SRAM pool watermark; a non-zero probe failure (or an
// [sram] EXHAUSTED line on the console) means the 60 KiB pool starved.
//
// Build:
//
//	../../dev/llgo.sh build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"net"
	"strconv"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const (
	rounds = 6

	// The blob's TX eb payload size whose pool request is 1694 + the
	// 0x300 pad = 2462 -> the 2496 recycler class (the xiaozhi EXHAUSTED
	// req). probeRounds is high enough that a non-recycling pool runs out
	// of its ~28 KiB of free bump space in the middle of the first round.
	probeSize   = 1694
	probeRounds = 60
)

func main() {
	defer wifi.Finish()
	println("=== esp32s31 SRAM pool stress probe ===")
	println("stage0 pool:", int(wifi.ScratchMark()))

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
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		println("FAIL wifi.Connect:", err.Error())
		return
	}
	if waitIP() == "" {
		println("FAIL no DHCP lease")
		return
	}
	println("PASS wifi associated, pool:", int(wifi.ScratchMark()))

	fails := 0
	for r := 0; r < rounds; r++ {
		aps, err := wifi.Scan(wifi.ScanOptions{Max: 16, TimeoutMs: 8000})
		if err != nil {
			println("round", r, "scan err:", err.Error())
		}
		for i := 0; i < 4; i++ {
			tcpChurn(900 + i*300)
		}
		pf := int(wifi.SramProbe(probeSize, probeRounds))
		fails += pf
		println("round", r, "aps:", len(aps), "pool:", int(wifi.ScratchMark()), "probe fails:", pf)
	}
	if fails == 0 {
		println("PASS sram pool stress: 0 alloc fails")
	} else {
		println("FAIL sram pool stress:", fails, "alloc fails")
	}
}

func waitIP() string {
	sub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer sub.Close()
	for attempt := 0; attempt < 3; attempt++ {
		ev, err := sub.Next(15000)
		if err != nil {
			continue
		}
		if ev.Kind == wifi.EvGotIP {
			return "ok"
		}
		_ = wifi.Connect()
	}
	return ""
}

// tcpChurn sends one HTTP request of the given payload size and closes the
// connection: the varying TX frame sizes the blob's TX ebs are allocated
// from, the way the xiaozhi WS uplink drives the pool.
func tcpChurn(payload int) bool {
	conn, err := net.DialTimeout("tcp", churnAddr, 3*time.Second)
	if err != nil {
		return false
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	head := "POST / HTTP/1.0\r\nHost: probe\r\nContent-Length: " +
		strconv.Itoa(payload) + "\r\n\r\n"
	if _, err := conn.Write([]byte(head)); err != nil {
		conn.Close()
		return false
	}
	body := make([]byte, payload)
	for i := range body {
		body[i] = byte('a' + i%26)
	}
	if _, err := conn.Write(body); err != nil {
		conn.Close()
		return false
	}
	buf := make([]byte, 256)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _ = conn.Read(buf)
	conn.Close()
	return true
}

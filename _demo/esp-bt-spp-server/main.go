// Baremetal ESP32-S31 SPP server: listen on SCN 1 and echo everything a
// peer sends back, forever. Pair with _demo/esp-bt-spp-client on the other
// board (or bumble's spp-client on a workstation).
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

func main() {
	println("=== esp32s31 baremetal SPP server (SCN 1) ===")

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("PASS bt.Init ready=", bt.Ready())

	if err := bt.SetName("llgo-spp-server"); err != nil {
		println("FAIL SetName:", err.Error())
		return
	}
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-spp-echo"}); err != nil {
		println("FAIL SPPListen:", err.Error())
		return
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL SetDiscoverable:", err.Error())
		return
	}
	println("PASS discoverable: page scan on, waiting for a peer (forever)")

	for {
		conn, err := bt.SPPAccept(60000)
		if err != nil {
			if err == bt.ErrTimeout {
				println("idle: no peer yet")
				continue
			}
			println("FAIL SPPAccept:", err.Error())
			time.Sleep(2 * time.Second)
			continue
		}
		println("PASS peer connected handle=", int(conn.Handle()), "addr=", conn.AddrString())

		buf := make([]byte, 1024)
		total := 0
		for {
			n, err := conn.Read(buf, 30000)
			if err != nil {
				println("peer read end:", err.Error(), "echoed=", total)
				break
			}
			if n > 0 {
				if _, werr := conn.Write(buf[:n], 5000); werr != nil {
					println("FAIL echo write:", werr.Error())
					break
				}
				total += n
				println("echoed", total)
			}
		}
		conn.Close()
		println("peer closed; back to accept")
	}
}

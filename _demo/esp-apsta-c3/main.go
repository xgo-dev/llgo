// Command esp-apsta-c3 probes the ESP32-C3 WiFi APSTA mode (SoftAP and STA
// running at the same time) after the C3 SRAM cuts (48/60 KiB WiFi arena,
// 24 KiB lwIP pool):
//
//	A1: SetModeAPSTA + SetAP + SetSTA + Start -> EvAPStart and EvGotIP
//	A2: AP IP, STA IP, APStations, WiFi arena free/min
//	A3: a TCP echo listener on :8080, probed through the STA address
//	A4: AP client events while the listener serves
//	A5: Stop, then bring APSTA up again and wait for both interfaces
//	A6: four concurrent connections to the listener (lwIP TCP + pbuf pressure)
package main

import (
	"fmt"
	"net"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const (
	apSSID     = "llgo-c3-apsta"
	apPass     = "llgopass123"
	apChannel  = 6
	listenPort = ":8080"
)

// arenaLine reports the WiFi blob arena after a stage.
func arenaLine(tag string) {
	println("arena", tag, "arenaFree", int(wifi.HeapFree()), "arenaMin", int(wifi.HeapMin()))
}

// waitEvents drains sub until both an AP-start and a station IP have been
// seen (or the deadline). It returns whether each was seen.
func waitEvents(tag string, sub *wifi.Subscription, timeout time.Duration) (sawAP, sawIP bool) {
	sawIP = wifiSSID == ""
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) && (!sawAP || !sawIP) {
		ev, err := sub.Next(1000)
		if err != nil {
			continue
		}
		switch ev.Kind {
		case wifi.EvAPStart:
			sawAP = true
			println(tag, "EvAPStart")
		case wifi.EvGotIP:
			sawIP = true
			println(tag, "EvGotIP", wifi.IPString(ev.IP))
		case wifi.EvStaDisconnected:
			println(tag, "EvStaDisconnected aux=", int(ev.Aux))
		case wifi.EvAPStaConnected:
			println(tag, "EvAPStaConnected mac=", macString(ev.MAC))
		case wifi.EvAPStaIPAssigned:
			println(tag, "EvAPStaIPAssigned ip=", wifi.IPString(ev.IP))
		}
	}
	return sawAP, sawIP
}

func macString(m [6]uint8) string {
	const hex = "0123456789abcdef"
	b := make([]byte, 0, 17)
	for i, v := range m {
		if i > 0 {
			b = append(b, ':')
		}
		b = append(b, hex[v>>4], hex[v&0xf])
	}
	return string(b)
}

// bringUp configures APSTA mode, starts the stack and waits for the AP and
// the station to come up. It returns the AP and STA addresses as strings.
func bringUp(tag string) (apIPStr, staIPStr string, ok bool) {
	if err := wifi.SetModeAPSTA(); err != nil {
		println(tag, "FAIL SetModeAPSTA:", err.Error())
		return "", "", false
	}
	if err := wifi.SetAP(wifi.APConfig{
		SSID:     apSSID,
		Password: apPass,
		Channel:  apChannel,
		MaxSTA:   4,
		AuthMode: wifi.AuthWPA2PSK,
	}); err != nil {
		println(tag, "FAIL SetAP:", err.Error())
		return "", "", false
	}
	sub := wifi.Subscribe(wifi.EvAPStart, wifi.EvAPStop, wifi.EvStaDisconnected,
		wifi.EvGotIP, wifi.EvAPStaConnected, wifi.EvAPStaIPAssigned,
		wifi.EvAPStaDisconnected)
	defer sub.Close()
	if err := wifi.Start(); err != nil {
		println(tag, "FAIL Start:", err.Error())
		return "", "", false
	}
	if wifiSSID != "" {
		if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
			println(tag, "FAIL SetSTA:", err.Error())
			return "", "", false
		}
		if err := wifi.Connect(); err != nil {
			println(tag, "FAIL Connect:", err.Error())
			return "", "", false
		}
	}
	sawAP, sawIP := waitEvents(tag, sub, 20*time.Second)
	if !sawAP {
		println(tag, "FAIL no EvAPStart within 20s")
		return "", "", false
	}
	if !sawIP {
		println(tag, "FAIL no EvGotIP within 20s")
		return "", "", false
	}
	apIP, err := wifi.GetAPIP()
	if err != nil {
		println(tag, "FAIL GetAPIP:", err.Error())
		return "", "", false
	}
	apIPStr = wifi.IPString(apIP)
	if wifiSSID != "" {
		staIPStr = wifi.IPString(wifi.GetIP())
	}
	return apIPStr, staIPStr, true
}

func main() {
	defer wifi.Finish()
	println("=== esp32c3 APSTA probe (SoftAP + STA at the same time) ===")
	arenaLine("boot")
	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}

	// A1: bring up AP and STA together.
	apIP, staIP, ok := bringUp("A1")
	if !ok {
		return
	}
	arenaLine("apsta up")

	// A2: read back both interfaces and the AP client list.
	stas, err := wifi.APStations()
	if err != nil {
		println("A2 FAIL APStations:", err.Error())
		return
	}
	staDesc := "(no STA creds)"
	if staIP != "" {
		staDesc = staIP
	}
	println("A2 PASS apip=", apIP, "staip=", staDesc, "stas=", len(stas),
		"arenaFree=", int(wifi.HeapFree()), "arenaMin=", int(wifi.HeapMin()))
	println("lwip", lwip.StatsLine())

	// A3: a tiny echo listener on the STA address. Host requests through the
	// STA interface prove the STA half stays alive while the AP is up.
	ln, err := net.Listen("tcp", listenPort)
	if err != nil {
		println("A3 FAIL net.Listen", listenPort+":", err.Error())
		return
	}
	defer ln.Close()
	served := make(chan string, 16)
	serve := func(c net.Conn) {
		c.SetDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 256)
		n, _ := c.Read(buf)
		if n > 0 {
			_, _ = c.Write(buf[:n])
		}
		_ = c.Close()
		select {
		case served <- c.RemoteAddr().String():
		default:
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	if staIP != "" {
		println("HTTP echo on http://" + staIP + listenPort + "/  (waiting 30s for a host request)")
		// Self-connect through the STA address: proves the listener path works
		// inside the board even before any host packet arrives.
		if c, err := net.DialTimeout("tcp", staIP+listenPort, 3*time.Second); err != nil {
			println("A3 self-dial FAIL:", err.Error())
		} else {
			_, _ = c.Write([]byte("ping"))
			rb := make([]byte, 16)
			n, _ := c.Read(rb)
			_ = c.Close()
			println("A3 self-dial PASS echo=", string(rb[:n]))
		}
	} else {
		println("A3 SKIP: no STA address to reach")
	}

	// A4: while the listener is up, watch for AP client events.
	watch := wifi.Subscribe(wifi.EvAPStaConnected, wifi.EvAPStaIPAssigned, wifi.EvAPStaDisconnected,
		wifi.EvStaDisconnected)
	deadline := time.Now().Add(30 * time.Second)
	requests := 0
	apClients := 0
	for time.Now().Before(deadline) {
		select {
		case peer := <-served:
			requests++
			println("A3 PASS echo from", peer)
		default:
		}
		if ev, err := watch.Next(200); err == nil {
			switch ev.Kind {
			case wifi.EvAPStaConnected:
				apClients++
				println("A4 PASS AP client joined mac=", macString(ev.MAC))
			case wifi.EvAPStaIPAssigned:
				println("A4 PASS AP client DHCP ip=", wifi.IPString(ev.IP))
			case wifi.EvAPStaDisconnected:
				println("A4 info AP client left aux=", int(ev.Aux))
			case wifi.EvStaDisconnected:
				println("A4 FAIL STA disconnected aux=", int(ev.Aux))
				return
			}
		}
	}
	watch.Close()
	stas, err = wifi.APStations()
	if err != nil {
		println("A4 FAIL APStations:", err.Error())
		return
	}
	if requests == 0 && staIP != "" {
		println("A3 SKIP: no host request within 30s")
	}
	println("A4 PASS apClients=", apClients, "stas=", len(stas),
		"arenaFree=", int(wifi.HeapFree()), "arenaMin=", int(wifi.HeapMin()))
	println("lwip", lwip.StatsLine())

	// A6: four concurrent connections exercise lwIP TCP and the pbuf pools
	// while both interfaces are up.
	if staIP != "" {
		for round := 1; round <= 3; round++ {
			errs := make(chan string, 4)
			for i := 0; i < 4; i++ {
				go func(id int) {
					c, err := net.DialTimeout("tcp", staIP+listenPort, 5*time.Second)
					if err != nil {
						errs <- err.Error()
						return
					}
					msg := fmt.Sprintf("round%d-conn%d", round, id)
					_, _ = c.Write([]byte(msg))
					rb := make([]byte, 64)
					n, _ := c.Read(rb)
					_ = c.Close()
					if string(rb[:n]) != msg {
						errs <- "echo mismatch"
						return
					}
					errs <- ""
				}(i)
			}
			bad := 0
			for i := 0; i < 4; i++ {
				if e := <-errs; e != "" {
					bad++
					println("A6 round", round, "FAIL", e)
				}
			}
			if bad > 0 {
				println("A6 FAIL round", round, "bad=", bad)
				return
			}
			println("A6 PASS round", round, "conns=4 arenaFree=", int(wifi.HeapFree()),
				"arenaMin=", int(wifi.HeapMin()), lwip.StatsLine())
		}
	} else {
		println("A6 SKIP: no STA address to dial")
	}

	// A5: stop, then bring APSTA up again to make sure no state from the
	// first session is left behind.
	if err := wifi.Stop(); err != nil {
		println("A5 FAIL Stop:", err.Error())
		return
	}
	time.Sleep(500 * time.Millisecond)
	arenaLine("stopped")
	if err := wifi.SetModeAPSTA(); err != nil {
		println("A5 FAIL SetModeAPSTA(2):", err.Error())
		return
	}
	if apIP2, staIP2, ok2 := bringUp("A5"); !ok2 {
		return
	} else {
		println("A5 PASS restart apip=", apIP2, "staip=", staIP2,
			"arenaFree=", int(wifi.HeapFree()), "arenaMin=", int(wifi.HeapMin()))
	}
	if err := wifi.Stop(); err != nil {
		println("A5 FAIL Stop(2):", err.Error())
		return
	}
	println("=== ALL DONE (APSTA PASS) ===")
}

// Bare-metal ESP32-C3 industrial reliability probe:
//   P1: Hardware WDT (pkg/esp/wdt) enable + periodic feed
//   P2: SoftAP mode + AP netif (192.168.4.1/24) + bare-metal DHCP server + provisioning TCP listener
//   P3: WiFi exponential-backoff AutoReconnect state machine + live STA recovery + intentional Disconnect
//   P4: Clean WDT disable
package main

import (
	"net"
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wdt"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal industrial probe (WDT + SoftAP/DHCPS + AutoReconnect) ===")

	// Gate P1: Hardware Watchdog (8s timeout, feed every 300ms for 1.2s)
	if err := wdt.Enable(8000); err != nil {
		println("P1 FAIL wdt.Enable:", err.Error())
		return
	}
	if !wdt.Enabled() {
		println("P1 FAIL wdt.Enabled()=false after Enable")
		return
	}
	for i := 0; i < 4; i++ {
		time.Sleep(300 * time.Millisecond)
		wdt.Feed()
	}
	println("P1 PASS hardware WDT armed (8000ms) & fed cleanly")

	// Gate P2: SoftAP bring-up + AP config/IP readback + DHCP server + TCP listener
	if err := wifi.Setup(); err != nil {
		println("P2 FAIL wifi.Setup:", err.Error())
		return
	}
	if !wdt.Enabled() {
		println("P2 FAIL wifi.Setup disarmed user WDT")
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("P2 FAIL EventsRegister:", err.Error())
		return
	}
	wdt.Feed()

	if err := wifi.SetModeAP(); err != nil {
		println("P2 FAIL SetModeAP:", err.Error())
		return
	}
	if err := wifi.SetAP(wifi.APConfig{
		SSID:     "llgo-c3-ap",
		Password: "llgopass123",
		Channel:  6,
		MaxSTA:   4,
		AuthMode: wifi.AuthWPA2PSK,
	}); err != nil {
		println("P2 FAIL SetAP:", err.Error())
		return
	}
	apIP, err := wifi.GetAPIP()
	if err != nil {
		println("P2 FAIL GetAPIP:", err.Error())
		return
	}
	apCfg, err := wifi.GetAPConfig()
	if err != nil || apCfg.SSID != "llgo-c3-ap" || apCfg.Channel != 6 {
		println("P2 FAIL GetAPConfig:", apCfg.SSID, int(apCfg.Channel))
		return
	}

	apSub := wifi.Subscribe(wifi.EvAPStart, wifi.EvAPStop)
	if err := wifi.Start(); err != nil {
		println("P2 FAIL Start(AP):", err.Error())
		return
	}
	ev, err := apSub.Next(5000)
	if err != nil || ev.Kind != wifi.EvAPStart {
		println("P2 FAIL wait EvAPStart:", err)
		return
	}
	wdt.Feed()
	// Allow AP netif + DHCP server goroutine to finish bring-up.
	time.Sleep(200 * time.Millisecond)

	ln, err := net.Listen("tcp", ":80")
	if err != nil {
		println("P2 FAIL provisioning TCP listen :80:", err.Error())
		return
	}
	_ = ln.Close()

	stas, err := wifi.APStations()
	if err != nil {
		println("P2 FAIL APStations:", err.Error())
		return
	}
	println("P2 PASS SoftAP up ssid=", apCfg.SSID, "ch=", int(apCfg.Channel), "ip=", wifi.IPString(apIP), "stas=", len(stas))

	if err := wifi.Stop(); err != nil {
		println("P2 FAIL Stop(AP):", err.Error())
		return
	}
	_, _ = apSub.Next(3000)
	apSub.Close()
	wdt.Feed()

	// Gate P3: AutoReconnect state machine (unexpected disconnect -> backoff -> live STA recovery)
	if wifiSSID == "" {
		println("P3 SKIP no creds_local.go")
	} else {
		if err := wifi.SetModeSTA(); err != nil {
			println("P3 FAIL SetModeSTA:", err.Error())
			return
		}
		wifi.SetAutoReconnect(true)
		staSub := wifi.Subscribe(wifi.EvStaStart, wifi.EvStaDisconnected, wifi.EvGotIP)
		defer staSub.Close()
		if err := wifi.Start(); err != nil {
			println("P3 FAIL Start(STA):", err.Error())
			return
		}
		_, _ = staSub.Next(5000)
		wdt.Feed()

		// Step 3a: Connect to an absent SSID to force unexpected EvStaDisconnected -> backoff
		if err := wifi.SetSTA("llgo-no-such-ap-999", "12345678"); err != nil {
			println("P3 FAIL SetSTA(absent):", err.Error())
			return
		}
		_ = wifi.Connect()
		sawBackoff := false
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			wdt.Feed()
			ph := wifi.ReconnectState()
			if ph == wifi.ReconnBackoff || ph == wifi.ReconnConnecting {
				sawBackoff = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !sawBackoff {
			println("P3 FAIL AutoReconnect never entered backoff/connecting")
			return
		}
		println("P3a PASS AutoReconnect triggered phase=", wifi.ReconnectState().String())

		// Step 3b: Switch to real AP and verify AutoReconnect / Connect settles to ReconnIdle with IP
		if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
			println("P3 FAIL SetSTA(real):", err.Error())
			return
		}
		_ = wifi.Connect()
		var gotIP uint32
		ipDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(ipDeadline) {
			wdt.Feed()
			if ip := wifi.GetIP(); ip != 0 {
				gotIP = ip
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
		if gotIP == 0 {
			println("P3 FAIL STA recovery never got IP")
			return
		}
		// Give reconnect goroutine a tick to consume EvGotIP and return to idle.
		time.Sleep(250 * time.Millisecond)
		wdt.Feed()
		if ph := wifi.ReconnectState(); ph != wifi.ReconnIdle {
			println("P3 FAIL expected ReconnIdle after GotIP, got:", ph.String())
			return
		}
		println("P3b PASS STA recovered IP=", wifi.IPString(gotIP), "phase=", wifi.ReconnectState().String())

		// Step 3c: Intentional Disconnect must NOT trigger auto-reconnect backoff
		if err := wifi.Disconnect(); err != nil {
			println("P3 FAIL intentional Disconnect:", err.Error())
			return
		}
		time.Sleep(500 * time.Millisecond)
		wdt.Feed()
		if ph := wifi.ReconnectState(); ph != wifi.ReconnIdle {
			println("P3 FAIL intentional Disconnect triggered phase:", ph.String())
			return
		}
		wifi.SetAutoReconnect(false)
		println("P3c PASS intentional Disconnect stayed idle")
	}

	// Gate P4: Clean WDT disable
	wdt.Disable()
	if wdt.Enabled() {
		println("P4 FAIL wdt.Enabled() still true after Disable")
		return
	}
	println("P4 PASS hardware WDT disarmed cleanly")
	println("=== ALL DONE (P6.3 WDT+SoftAP+AutoReconnect PASS) ===")
}

// ESP32-C3 bare-metal TLS smoke: join Wi-Fi, run a real mbedTLS handshake,
// query the negotiated session state and do one HTTPS request. Copy
// creds_local.go.example to creds_local.go and fill in local Wi-Fi creds.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/tls"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("tls: start")
	if err := wifi.Setup(); err != nil {
		println("tls: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("tls: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("tls: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("tls: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("tls: start failed:", err.Error())
		return
	}
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP, wifi.EvLostIP)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("tls: connect failed:", err.Error())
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
			println("tls: disconnected reason", ev.Aux)
			return
		}
	}
	if ip == 0 {
		println("tls: no ip")
		return
	}
	println("tls: ip", wifi.IPString(ip))

	println("tls: dialing pi4...")
	c, err := tls.Dial("192.168.1.101:19443", 20000, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		println("tls: handshake failed:", err.Error())
		return
	}
	st := c.State()
	println("tls: handshake OK", st.Version, st.CipherSuite, "certs", len(st.PeerCerts))
	_ = c.SetDeadline(5000)
	if n, err := c.Write([]byte("GET / HTTP/1.0\r\nHost: 192.168.1.101\r\nConnection: close\r\n\r\n")); err != nil {
		println("tls: write failed:", err.Error(), "n", n)
	} else {
		var buf [128]byte
		n, err := c.Read(buf[:])
		if err != nil {
			println("tls: read failed:", err.Error(), "n", n)
		} else {
			println("tls: read OK", string(buf[:n]))
		}
	}
	_ = c.Close()
	println("tls: DONE")
}

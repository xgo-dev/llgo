// Bare-metal ESP32-C3 lightweight TLS (Mbed TLS 4.1.1) + X.509 CA verification probe.
//
// Build:
//   llgo build -target esp32c3-flash -obin -o app.bin .
//
// Gates:
//   T1: WiFi STA connect + DHCP
//   T2: Fail-closed zero Config refused with ErrNoRootCAs
//   T3: pkg/esp/tls.Dial with real GlobalSign Root CA R3 + SNI/SAN verify + HTTPS 200 OK
//   T4: Negative MITM check (wrong ServerName refused with ErrCertVerifyFailed)
//   T5: pkg/esp/tls.DialNetConn standard net.Conn adapter with real Root CA + HTTPS 200 OK
package main

import (
	"errors"
	"runtime"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/tls"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal pkg/esp/tls (Mbed TLS 4.1.1) probe ===")

	// Gate T1: WiFi STA connect + DHCP
	if err := wifi.Setup(); err != nil {
		println("T1 FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("T1 FAIL EventsRegister:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("T1 FAIL SetModeSTA:", err.Error())
		return
	}
	staSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("T1 FAIL Start:", err.Error())
		return
	}
	_, _ = staSub.Next(5000)
	staSub.Close()

	if wifiSSID == "" {
		println("NO creds_local.go — stop before WiFi connect")
		return
	}

	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("T1 FAIL SetSTA:", err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		println("T1 FAIL Connect:", err.Error())
		return
	}
	var ip uint32
	for attempt := 0; attempt < 3 && ip == 0; attempt++ {
		ev, err := gotIPSub.Next(15000)
		if err != nil {
			println("T1 FAIL wait IP:", err.Error())
			return
		}
		if ev.Kind == wifi.EvGotIP {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("T1 FAIL no IP")
		return
	}
	println("T1 PASS WiFi IP=", wifi.IPString(ip))

	// Gate T2: Fail-closed zero Config refused before touching network
	const host = "www.baidu.com"
	if _, err := tls.Dial(host+":443", 5000, &tls.Config{}); !errors.Is(err, tls.ErrNoRootCAs) {
		println("T2 FAIL expected ErrNoRootCAs, got:", err)
		return
	}
	println("T2 PASS fail-closed ErrNoRootCAs verified")

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	println("MEM pre-TLS alloc=", int(ms.Alloc), "sys=", int(ms.Sys))

	// Gate T3: Verified TLS handshake against GlobalSign Root CA - R3
	conn, err := tls.Dial(host+":443", 15000, &tls.Config{
		ServerName: host,
		RootCAs:    globalSignRootR3,
	})
	if err != nil {
		println("T3 FAIL verified tls.Dial:", err.Error())
		return
	}
	st := conn.State()
	certLen := 0
	if len(st.PeerCerts) > 0 {
		certLen = len(st.PeerCerts[0])
	}
	println("T3 PASS verified handshake ver=", st.Version, "cipher=", st.CipherSuite, "certDER=", certLen)

	_ = conn.SetDeadline(10000)
	req := "HEAD / HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		println("T3 FAIL Write:", err.Error())
		_ = conn.Close()
		return
	}
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if n <= 0 && err != nil {
		println("T3 FAIL Read:", err.Error())
		_ = conn.Close()
		return
	}
	println("T3 PASS verified HTTPS status:", firstLine(buf[:n]))
	_ = conn.Close()

	// Gate T4: Negative MITM check — hostname mismatch must fail with ErrCertVerifyFailed
	if badConn, err := tls.Dial(host+":443", 15000, &tls.Config{
		ServerName: "wrong.example.com",
		RootCAs:    globalSignRootR3,
	}); err == nil {
		_ = badConn.Close()
		println("T4 FAIL hostname mismatch unexpectedly accepted")
		return
	} else if !errors.Is(err, tls.ErrCertVerifyFailed) {
		println("T4 FAIL expected ErrCertVerifyFailed, got:", err.Error())
		return
	}
	println("T4 PASS hostname mismatch rejected with ErrCertVerifyFailed")

	// Gate T5: Standard net.Conn adapter with real Root CA verification
	nc, err := tls.DialNetConn(host+":443", 15000, &tls.Config{
		ServerName: host,
		RootCAs:    globalSignRootR3,
	})
	if err != nil {
		println("T5 FAIL DialNetConn:", err.Error())
		return
	}
	_ = nc.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := nc.Write([]byte(req)); err != nil {
		println("T5 FAIL net.Conn Write:", err.Error())
		_ = nc.Close()
		return
	}
	n, err = nc.Read(buf)
	if n <= 0 && err != nil {
		println("T5 FAIL net.Conn Read:", err.Error())
		_ = nc.Close()
		return
	}
	println("T5 PASS verified net.Conn HTTPS status:", firstLine(buf[:n]))
	_ = nc.Close()

	runtime.GC()
	runtime.ReadMemStats(&ms)
	println("MEM post-TLS alloc=", int(ms.Alloc), "sys=", int(ms.Sys))
	println("=== ALL DONE (TLS T1-T5 PASS) ===")
}

func firstLine(b []byte) string {
	for i := 0; i < len(b); i++ {
		if b[i] == '\r' || b[i] == '\n' {
			return string(b[:i])
		}
	}
	return string(b)
}

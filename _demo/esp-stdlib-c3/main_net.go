//go:build net

// WiFi STA + Go stdlib net checks (DNS, TCP dial, UDP loopback, TCP loopback
// listen/accept) on the ESP32-C3 bare-metal profile. Build with
// `-tags net`.
package main

func main() {
	println("=== esp32c3 baremetal stdlib net probe ===")
	if wifiSSID == "" {
		println("STDLIB net SKIP: no creds_local.go")
		summary()
		return
	}
	testNet()
	summary()
}

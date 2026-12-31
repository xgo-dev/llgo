//go:build !net && !crypto

// Command esp-stdlib-c3 exercises the Go standard-library packages that a
// normal Go program uses on the ESP32-C3 bare-metal profile (target
// esp32c3-flash). The default build runs the pure-stdlib checks:
// os/fmt/io/bufio/bytes/strings/strconv, sort, math/rand, time, regexp,
// flag, log, encoding/json. The `crypto` tag adds
// crypto/{sha256,hmac,rand}; the `net` tag runs the WiFi + stdlib net
// checks (DNS, TCP dial, UDP/TCP loopback) instead. The pieces do not fit
// one image's SRAM together on the C3.
//
// net/http and crypto/tls do not link for C3 at all (their .data/.bss
// tables exceed the 232 KiB SRAM band); see artifacts/stdlib-support.md.
//
// Build:
//
//	llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app .
//	llgo build -target esp32c3-flash -goroutine-stack-size 8192 -tags crypto -obin -o app-crypto .
//	llgo build -target esp32c3-flash -goroutine-stack-size 8192 -tags net -obin -o app-net .
package main

func main() {
	println("=== esp32c3 baremetal stdlib probe ===")
	testCore()
	testStrings()
	testTime()
	testRegexp()
	testFlagLog()
	testJSON()
	summary()
}

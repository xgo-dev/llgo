package main

// Default empty WiFi credentials so this demo compiles out of the box.
// Copy creds_local.go.example to creds_local.go (gitignored) to override via init().
var (
	wifiSSID     = ""
	wifiPassword = ""
)

// Fast host: plain HTTP/1.0 GET / with no server-side delay.
var psFastHost = "www.baidu.com"

// Slow host: delays the response, so the station sits idle in modem sleep
// before the response arrives and the wake-up latency is visible.
var psDelayHost = "httpbin.org"
var psDelayPath = "/delay/2"

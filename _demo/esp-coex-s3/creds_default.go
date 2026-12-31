package main

// Default empty WiFi credentials so this demo compiles out of the box.
// Copy creds_local.go.example to creds_local.go (gitignored) to override via init().
var (
	wifiSSID     = ""
	wifiPassword = ""
)

// coexHost is the HTTP endpoint the WiFi traffic targets while BLE is live.
// Override it in creds_local.go if needed.
var coexHost = "www.baidu.com"

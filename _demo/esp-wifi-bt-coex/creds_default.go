package main

// Default empty WiFi credentials so this demo compiles out of the box.
// Copy creds_local.go.example to creds_local.go (gitignored) to override via init().
var (
	wifiSSID     = ""
	wifiPassword = ""
	churnAddr    = "192.168.1.1:80"
)

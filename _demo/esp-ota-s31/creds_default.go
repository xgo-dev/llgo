package main

// Default values so this demo builds and runs its status/update logic out of
// the box. Copy creds_local.go.example to creds_local.go (gitignored) to
// override via init().
var (
	wifiSSID     = ""
	wifiPassword = ""
	otaBaseURL   = "http://192.168.1.100:8000"
)

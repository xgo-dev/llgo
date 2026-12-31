package main

// Default empty settings so this demo compiles out of the box. Copy
// creds_local.go.example to creds_local.go (gitignored) to set the AP
// credentials and the optional WebSocket echo endpoint.
var (
	wifiSSID     = ""
	wifiPassword = ""

	// sntpServer is the SNTPv4 server queried after DHCP (numeric IP or
	// host name).
	sntpServer = "ntp.aliyun.com"

	// wsAddr is the optional "host:port" WebSocket echo endpoint; empty
	// skips the WebSocket gate.
	wsAddr = ""
	wsPath = "/"
)

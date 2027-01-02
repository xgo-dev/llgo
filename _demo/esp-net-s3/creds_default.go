//go:build !creds_local

package main

// esp-emu's built-in WPA2 SoftAP defaults; this demo targets the emulator's
// user-mode network (firmware 192.168.4.2, host-loopback gateway 192.168.4.1).
var wifiSSID = "myssid"
var wifiPass = "mypassword"

// peerHost/sntpHost default to the emulator's user-mode gateway. Local board
// builds override them in the gitignored creds_local.go.
var peerHost = "192.168.4.1"
var sntpHost = "pool.ntp.org"

//go:build !creds_local

package main

var wifiSSID = "myssid"
var wifiPass = "mypassword"

// peerHost defaults to the emulator's user-mode gateway. A board build
// overrides it in the gitignored creds_local.go.
var peerHost = "192.168.4.1"

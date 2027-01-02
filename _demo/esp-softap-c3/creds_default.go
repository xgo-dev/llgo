//go:build !creds_local

package main

// esp-emu's built-in WPA2 AP defaults for APSTA builds.
var staSSID = "myssid"
var staPass = "mypassword"

// peerHost is empty for the emulator APSTA demo; local board builds set it.
var peerHost = ""

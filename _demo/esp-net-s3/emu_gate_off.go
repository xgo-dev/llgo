//go:build !emu_gate

package main

// emuGate skips only the public SNTP lookup in offline emulator gates; the
// default build still exercises the normal external NTP path.
const emuGate = false

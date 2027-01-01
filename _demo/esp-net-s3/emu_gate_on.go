//go:build emu_gate

package main

// emuGate skips only the public SNTP lookup in offline emulator gates; the
// remaining TCP/UDP/TLS/WS checks stay active against local host servers.
const emuGate = true

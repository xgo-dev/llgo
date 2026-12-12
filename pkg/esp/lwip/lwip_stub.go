//go:build !llgo || !baremetal || llgo.idf || !esp32c3flash

// Package lwip provides the bare-metal lwIP 2.2.0 TCP/IP stack on supported ESP targets.
package lwip

// StatsLine returns an empty string on non-baremetal builds.
func StatsLine() string { return "" }

//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s31 && !esp32s3)

// Package lwip provides the bare-metal lwIP 2.2.0 TCP/IP stack on supported ESP targets.
package lwip

// StatsLine returns an empty string on non-baremetal builds.
func StatsLine() string { return "" }

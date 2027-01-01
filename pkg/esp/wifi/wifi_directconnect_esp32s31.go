//go:build llgo && baremetal && esp32s31

package wifi

import "time"

// NewDirectConnectGuard returns a guard that can arm DirectConnect for
// bssid on channel. It binds the state machine (directconnect_guard.go) to
// the S31 blob's DirectConnect and the station's event stream.
func NewDirectConnectGuard(bssid [6]uint8, channel int) *DirectConnectGuard {
	return newDirectConnectGuard(bssid, channel,
		Subscribe(EvStaConnected, EvStaDisconnected), DirectConnect, time.Now)
}

//go:build llgo && baremetal && esp32s31

package wifi

import "time"

// DirectConnectGuard drives a stalled direct connect to completion.
//
// The s31 blob's rx delivery stalls on a share of connect attempts: the
// auth (or assoc) request leaves the chip, its response is never delivered,
// and the station sits until the blob's ~7 s auth timeout disconnects it
// with reason 2. Issuing DirectConnect again re-arms the blob's rx path and
// the handshake completes, so the guard re-arms once the handshake has been
// silent for stallMs instead of waiting the timeout out.
//
// The guard subscribes to the station's connect and disconnect events when
// it is created, so create it before the first Arm.
type DirectConnectGuard struct {
	bssid   [6]uint8
	channel int
	sub     *Subscription
	armedAt time.Time
	settled bool
}

// NewDirectConnectGuard returns a guard that can arm DirectConnect for
// bssid on channel.
func NewDirectConnectGuard(bssid [6]uint8, channel int) *DirectConnectGuard {
	return &DirectConnectGuard{
		bssid:   bssid,
		channel: channel,
		sub:     Subscribe(EvStaConnected, EvStaDisconnected),
	}
}

// Arm issues DirectConnect(bssid, channel) and restarts the stall clock.
func (g *DirectConnectGuard) Arm() int32 {
	g.drain()
	rc := DirectConnect(g.bssid, g.channel)
	// The stall clock starts when the call returns: DirectConnect takes
	// seconds (the blob arms the connect before it returns) and the auth
	// frame is already on air by then.
	g.armedAt = time.Now()
	g.settled = false
	return rc
}

// Poll drains the guard's events and re-arms the connect once stallMs have
// passed since the last arm without the station reporting connected.
// A re-arm returns the blob's rc; rearmed reports whether one happened.
func (g *DirectConnectGuard) Poll(stallMs int) (rc int32, rearmed bool) {
	g.drain()
	if g.settled || time.Since(g.armedAt) < time.Duration(stallMs)*time.Millisecond {
		return 0, false
	}
	rc = DirectConnect(g.bssid, g.channel)
	g.armedAt = time.Now()
	return rc, true
}

// Close drops the guard's event subscription.
func (g *DirectConnectGuard) Close() { g.sub.Close() }

func (g *DirectConnectGuard) drain() {
	for {
		ev, err := g.sub.Next(0)
		if err != nil {
			return
		}
		if ev.Kind == EvStaConnected || ev.Kind == EvStaDisconnected {
			g.settled = true
		}
	}
}

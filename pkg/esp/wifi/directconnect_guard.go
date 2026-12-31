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
// The guard follows the station through the connect and disconnect events:
// an EvStaConnected marks the connect settled (no more re-arms until the
// next Arm), and an EvStaDisconnected clears it again, so a failed handshake
// that eventually timed out is retried after the stall interval just like a
// silent one.
//
// The guard subscribes to the station's connect and disconnect events when
// it is created, so create it before the first Arm.
type DirectConnectGuard struct {
	bssid   [6]uint8
	channel int
	sub     *Subscription
	arm     func(bssid [6]uint8, channel int) int32
	now     func() time.Time

	armedAt   time.Time
	connected bool
}

// newDirectConnectGuard wires the guard to its clock, event subscription and
// DirectConnect call. The S31 build passes the real ones; host tests inject
// scripted fakes.
func newDirectConnectGuard(bssid [6]uint8, channel int, sub *Subscription,
	arm func(bssid [6]uint8, channel int) int32, now func() time.Time) *DirectConnectGuard {
	return &DirectConnectGuard{
		bssid:   bssid,
		channel: channel,
		sub:     sub,
		arm:     arm,
		now:     now,
	}
}

// Arm issues DirectConnect(bssid, channel) and restarts the stall clock.
func (g *DirectConnectGuard) Arm() int32 {
	g.drain()
	rc := g.arm(g.bssid, g.channel)
	// The stall clock starts when the call returns: DirectConnect takes
	// seconds (the blob arms the connect before it returns) and the auth
	// frame is already on air by then.
	g.armedAt = g.now()
	g.connected = false
	return rc
}

// Poll drains the guard's events and re-arms the connect once stallMs have
// passed since the last arm without the station reporting connected.
// A re-arm returns the blob's rc; rearmed reports whether one happened.
// A non-positive stallMs disables re-arming: Poll then reports (0, false)
// and never touches the blob.
func (g *DirectConnectGuard) Poll(stallMs int) (rc int32, rearmed bool) {
	g.drain()
	if stallMs <= 0 || g.connected {
		return 0, false
	}
	if g.now().Sub(g.armedAt) < time.Duration(stallMs)*time.Millisecond {
		return 0, false
	}
	rc = g.arm(g.bssid, g.channel)
	g.armedAt = g.now()
	return rc, true
}

// Connected reports whether the station has reported a successful connect
// since the last Arm. It becomes false again when an EvStaDisconnected
// arrives, which lets Poll arm the next attempt.
func (g *DirectConnectGuard) Connected() bool { return g.connected }

// Close drops the guard's event subscription.
func (g *DirectConnectGuard) Close() { g.sub.Close() }

func (g *DirectConnectGuard) drain() {
	for {
		ev, err := g.sub.Next(0)
		if err != nil {
			return
		}
		switch ev.Kind {
		case EvStaConnected:
			g.connected = true
		case EvStaDisconnected:
			g.connected = false
		}
	}
}

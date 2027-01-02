//go:build esp32c3 || esp32s31 || esp32s3

package i2s

import "testing"

func TestBMHalfDuplexRole(t *testing.T) {
	// C3/S3: both channels are created as master. While the peer is idle,
	// the enabled direction must stay master so it owns BCLK/WS (the C3
	// xiaozhi half-duplex capture/playback handoff).
	if bmEffectiveSlave(false, false, false, true) {
		t.Fatal("master became slave with an idle peer")
	}
	// Full-duplex: the second master joins a running master and becomes
	// the hardware slave.
	if !bmEffectiveSlave(false, true, false, true) {
		t.Fatal("second master stayed master beside a running master")
	}
	// A running slave does not force its peer to become a slave.
	if bmEffectiveSlave(false, true, true, true) {
		t.Fatal("master became slave beside a running slave")
	}
	// Explicit RoleSlave always stays a slave.
	for _, peerRunning := range []bool{false, true} {
		for _, peerSlave := range []bool{false, true} {
			if !bmEffectiveSlave(true, peerRunning, peerSlave, true) {
				t.Fatalf("explicit slave demoted: running=%v peerSlave=%v", peerRunning, peerSlave)
			}
		}
	}
	// S31 keeps both masters in a full-duplex pair.
	if bmEffectiveSlave(false, true, false, false) {
		t.Fatal("S31 master pair was auto-slaved")
	}
}

func TestBMLoopbackRequired(t *testing.T) {
	if bmLoopbackRequired(false, false, false, true) {
		t.Fatal("half-duplex idle peer requested loopback")
	}
	if !bmLoopbackRequired(false, true, false, true) {
		t.Fatal("C3/S3 duplex pair did not request loopback")
	}
	if !bmLoopbackRequired(false, true, true, false) {
		t.Fatal("explicit slave pair did not request loopback")
	}
	if bmLoopbackRequired(false, true, false, false) {
		t.Fatal("S31 master pair unexpectedly requested loopback")
	}
	if bmLoopbackRequired(true, false, false, true) {
		t.Fatal("single slave requested loopback without a running peer")
	}
}

//go:build esp32c3 || esp32s31 || esp32s3

package i2s

// bmEffectiveSlave picks the hardware clock role a channel must use when it
// is configured or enabled. An explicit RoleSlave stays a slave. On chips
// that require one master per full-duplex port (C3/S3), a master channel is
// demoted only when its peer is already running as master. If the peer is
// idle, the channel keeps the master role: a half-duplex pair enables one
// direction at a time, so the active direction must generate BCLK/WS itself.
func bmEffectiveSlave(roleSlave, peerRunning, peerSlave, chipDuplexSlave bool) bool {
	if roleSlave {
		return true
	}
	return chipDuplexSlave && peerRunning && !peerSlave
}

// bmLoopbackRequired reports whether tx_conf.sig_loopback must be set. The
// bit shares the BCLK/WS clock between the two directions of one port; it
// belongs to an active duplex pair (a running peer plus either a slave
// direction or a chip whose full-duplex pair always shares the clock), not
// to a half-duplex direction running alone.
func bmLoopbackRequired(slave, peerRunning, peerSlave, fullDuplexShare bool) bool {
	return peerRunning && (slave || peerSlave || fullDuplexShare)
}

//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s31 && !esp32s3)

// Host and non-ESP-NOW bare-metal builds: the vendor esp_now glue is not linked,
// so every binding returns errUnsupported (or a zero value) and vTaskDelay is a
// no-op. Host tests replace the package-level function values to drive the
// pure-Go layer. Init must never start the pump goroutine here: vTaskDelay is a
// no-op, so its loop would spin at full CPU.
package espnow

// The bindings are package-level variables so host tests can substitute a
// scripted driver and exercise the state machine in espnow.go. The default
// bodies are the honest stub: errUnsupported, never a fake frame.
var (
	glueABI = func() int32 { return glueABIVersion }

	initNow   = func() int32 { return errUnsupported }
	deinitNow = func() int32 { return errUnsupported }
	version   = func(out *uint32) int32 {
		_ = out
		return errUnsupported
	}
	send = func(mac *uint8, data *uint8, length int32) int32 {
		_, _, _ = mac, data, length
		return errUnsupported
	}
	addPeer = func(mac *uint8, lmk *uint8, channel int32, ifIdx int32, encrypt int32) int32 {
		_, _, _, _, _ = mac, lmk, channel, ifIdx, encrypt
		return errUnsupported
	}
	delPeer = func(mac *uint8) int32 {
		_ = mac
		return errUnsupported
	}
	peerExists = func(mac *uint8) int32 {
		_ = mac
		return 0
	}
	peerNum = func(total *int32, encrypted *int32) int32 {
		_, _ = total, encrypted
		return errUnsupported
	}
	setPMK = func(key *uint8) int32 {
		_ = key
		return errUnsupported
	}
	setPeerKey = func(mac *uint8, key *uint8) int32 {
		_, _ = mac, key
		return errUnsupported
	}
	setChannel = func(ch int32) int32 {
		_ = ch
		return errUnsupported
	}
	ownMAC = func(mac *uint8, ifIdx int32) {
		_, _ = mac, ifIdx
	}
	poll = func(kind *int32, mac *uint8, aux *int32, data *uint8, length *int32) int32 {
		_, _, _, _, _ = kind, mac, aux, data, length
		return 0
	}

	vTaskDelay = func(ticks uint32) { _ = ticks }

	// gosched is a no-op on the stub: the pump never runs and the host
	// scheduler has no bare-metal fibers to hand off to.
	gosched = func() {}
)

func ensureRadioPoller() {}

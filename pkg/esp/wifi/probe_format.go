package wifi

// Pure formatting/decoding helpers behind the S31 WiFi diagnostic probes in
// wifi_probe_esp32s31.go. They live untagged so host tests can pin them
// without linking the s31 driver glue.

// decodeRxCensus unpacks the beacon census word RxCensus reads:
// {target count [11:0], other count [23:12], target ssid len [31:24]}.
func decodeRxCensus(v uint32) (target, other, ssidLen int) {
	return int(v & 0xfff), int((v >> 12) & 0xfff), int((v >> 24) & 0xff)
}

// formatTxqLive renders the six txq frame words (q0..q5, 8 hex digits each)
// and the five txop status words (q0..q4, low nibble each) one probe call
// returns.
func formatTxqLive(v [12]uint32) string {
	const d = "0123456789abcdef"
	buf := make([]byte, 0, 90)
	buf = append(buf, "[txq] f:"...)
	for i := 0; i < 6; i++ {
		if i > 0 {
			buf = append(buf, ' ')
		}
		for sh := 28; sh >= 0; sh -= 4 {
			buf = append(buf, d[(v[i]>>uint(sh))&0xf])
		}
	}
	buf = append(buf, " t:"...)
	for i := 6; i < 11; i++ {
		buf = append(buf, byte('0'+v[i]&0xf), ' ')
	}
	return string(buf)
}

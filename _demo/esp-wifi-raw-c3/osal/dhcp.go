package osal

import "runtime"

// Minimal DHCP client over the blob's data plane. The S31 blob ships no
// TCP/IP stack, so the packets are built by hand: Ethernet II + IPv4 +
// UDP + BOOTP, per RFC 2131. The emu user-net gateway (192.168.4.1)
// answers on the AP side of the association; a plain DISCOVER -> OFFER ->
// REQUEST -> ACK round on 0.0.0.0:68 -> 255.255.255.255:67 is enough.

const (
	dhcpDISCOVER = 1
	dhcpOFFER    = 2
	dhcpREQUEST  = 3
	dhcpACK      = 5
)

func be16(b []byte, v uint16) { b[0] = byte(v >> 8); b[1] = byte(v) }

func be32(b []byte, v uint32) {
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}

func get32(b []byte, off int) uint32 {
	return uint32(b[off])<<24 | uint32(b[off+1])<<16 | uint32(b[off+2])<<8 | uint32(b[off+3])
}

// csumIP is the 16-bit ones-complement checksum over even-length data.
func csumIP(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	for sum>>16 != 0 {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

// dhcpOpt renders one option.
func dhcpOpt(out []byte, code byte, data []byte) int {
	out[0] = code
	out[1] = byte(len(data))
	copy(out[2:], data)
	return 2 + len(data)
}

// dhcpBuild assembles the full frame for one BOOTP message.
func dhcpBuild(op byte, xid uint32, mac [6]byte, opts []byte) []byte {
	// RFC 2131: options end with 255 then pad to a 32-bit boundary.
	padded := len(opts)
	if r := padded % 4; r != 0 {
		padded += 4 - r
	}
	const eth, iph, udph, boot = 14, 20, 8, 240 // boot = 236 fixed + magic
	udpLen := udph + boot + padded
	n := eth + iph + udpLen

	f := make([]byte, n)
	// Ethernet: broadcast dst, our MAC src, IPv4 ethertype.
	for i := 0; i < 6; i++ {
		f[i] = 0xff
	}
	copy(f[6:12], mac[:])
	f[12] = 0x08
	f[13] = 0x00

	// IPv4 header (checksummed).
	ip := f[eth:]
	ip[0] = 0x45
	ip[1] = 0x10
	be16(ip[2:4], uint16(iph+udpLen))
	ip[8] = 64 // ttl
	ip[9] = 17 // proto UDP
	ip[16], ip[17], ip[18], ip[19] = 255, 255, 255, 255
	be16(ip[10:12], uint16(csumIP(ip[:iph])))

	// UDP 68 -> 67, checksum 0 (allowed for BOOTP/DHCP).
	u := ip[iph:]
	be16(u[0:2], 68)
	be16(u[2:4], 67)
	be16(u[4:6], uint16(udpLen))

	// BOOTP request.
	b := u[udph:]
	b[0] = op
	b[1] = 1 // htype ethernet
	b[2] = 6 // hlen
	be32(b[4:8], xid)
	be16(b[10:12], 0x8000) // broadcast flag
	copy(b[28:34], mac[:])
	b[236], b[237], b[238], b[239] = 0x63, 0x82, 0x53, 0x63
	copy(b[boot:], opts)
	return f
}

// dhcpParse pulls (msg type, yiaddr, server id) out of a captured frame;
// ok requires an IPv4/UDP 67->68 BOOTP reply with a matching xid.
func dhcpParse(f []byte, xid uint32) (byte, [4]byte, [4]byte, bool) {
	var zero [4]byte
	const minLen = 14 + 20 + 8 + 240 // through the magic word
	if len(f) < minLen {
		return 0, zero, zero, false
	}
	if f[12] != 0x08 || f[13] != 0x00 {
		return 0, zero, zero, false
	}
	ip := f[14:]
	if ip[0]>>4 != 4 || ip[9] != 17 {
		return 0, zero, zero, false
	}
	u := f[14+20:]
	sport := uint16(u[0])<<8 | uint16(u[1])
	dport := uint16(u[2])<<8 | uint16(u[3])
	if sport != 67 || dport != 68 {
		return 0, zero, zero, false
	}
	b := u[8:]
	if b[0] != 2 || get32(b, 4) != xid { // op reply, our xid
		return 0, zero, zero, false
	}
	var yi, sid [4]byte
	copy(yi[:], b[16:20])
	for p := b[240:]; len(p) >= 2; {
		code, ln := p[0], int(p[1])
		if code == 0 { // pad
			p = p[1:]
			continue
		}
		if code == 255 || len(p) < 2+ln {
			break
		}
		switch code {
		case 53:
			if ln == 1 {
				return p[2], yi, sid, true
			}
		case 54:
			if ln == 4 {
				copy(sid[:], p[2:6])
			}
		}
		p = p[2+ln:]
	}
	return 0, yi, sid, false
}

// DhcpRequest runs DISCOVER -> OFFER -> REQUEST -> ACK and returns the
// leased address. tries = number of retransmits per phase.
func DhcpRequest(mac [6]byte, tries int) ([4]byte, bool) {
	var zero, ip, sid [4]byte
	const xid = uint32(0x53314f53) // "S1OS"

	var o [8]byte
	opts := make([]byte, 0, 24)
	n := dhcpOpt(o[:], 53, []byte{dhcpDISCOVER})
	opts = append(opts, o[:n]...)
	n = dhcpOpt(o[:], 55, []byte{1, 3, 6, 15})
	opts = append(opts, o[:n]...)
	opts = append(opts, 255)

	for try := 0; try < tries; try++ {
		txrc := DataTx(dhcpBuild(1, xid, mac, opts))
		println("wifi-raw: dhcp discover tx rc=", int(txrc), " rxseq=", int(RxSeq()))
		if _, yi, srv, ok := dhcpWait(xid, dhcpOFFER); ok {
			ip, sid = yi, srv
			break
		}
	}
	if ip == zero {
		return ip, false
	}

	// REQUEST echoes the offered address and server id.
	req := make([]byte, 0, 24)
	n = dhcpOpt(o[:], 53, []byte{dhcpREQUEST})
	req = append(req, o[:n]...)
	n = dhcpOpt(o[:], 50, ip[:])
	req = append(req, o[:n]...)
	n = dhcpOpt(o[:], 54, sid[:])
	req = append(req, o[:n]...)
	req = append(req, 255)

	for try := 0; try < tries; try++ {
		txrc := DataTx(dhcpBuild(1, xid, mac, req))
		println("wifi-raw: dhcp request tx rc=", int(txrc), " rxseq=", int(RxSeq()))
		if _, yi, _, ok := dhcpWait(xid, dhcpACK); ok {
			return yi, true
		}
	}
	return zero, false
}

// dhcpWait polls the RX mailbox for one BOOTP message of the wanted type
// for up to 2 seconds. Pace is timer-backed: ~1 ms between polls, no
// allocations on the empty path (see RxPollFast).
func dhcpWait(xid uint32, want byte) (byte, [4]byte, [4]byte, bool) {
	deadline := cEspTimerUs() + 2_000_000
	for cEspTimerUs() < deadline {
		if f := RxPollFast(); f != nil {
			if msg, yi, sid, ok := dhcpParse(f, xid); ok && msg == want {
				return msg, yi, sid, true
			}
		}
		next := cEspTimerUs() + 1000
		for cEspTimerUs() < next {
			// Yield: this wait runs on the cooperative fiber runtime, and a
			// bare spin here would starve the pp task - the task that drains
			// the TX queue the DISCOVER itself is sitting in.
			runtime.Gosched()
		}
	}
	return 0, [4]byte{}, [4]byte{}, false
}

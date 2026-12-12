package radio

import (
	"runtime"
	"time"
)

const (
	dhcpDISCOVER = 1
	dhcpOFFER    = 2
	dhcpREQUEST  = 3
	dhcpACK      = 5
)

type DHCPLease struct {
	IP      [4]byte
	Server  [4]byte
	Gateway [4]byte
	Mask    [4]byte
	DNS     [4]byte
}

func be16(b []byte, v uint16) { b[0] = byte(v >> 8); b[1] = byte(v) }
func be32(b []byte, v uint32) {
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}
func get16(b []byte, off int) uint16 { return uint16(b[off])<<8 | uint16(b[off+1]) }
func get32(b []byte, off int) uint32 {
	return uint32(b[off])<<24 | uint32(b[off+1])<<16 | uint32(b[off+2])<<8 | uint32(b[off+3])
}

func csumIP(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

func dhcpOpt(out []byte, code byte, data []byte) int {
	out[0] = code
	out[1] = byte(len(data))
	copy(out[2:], data)
	return 2 + len(data)
}

func dhcpBuild(op byte, xid uint32, mac [6]byte, opts []byte) []byte {
	padded := len(opts)
	if r := padded % 4; r != 0 {
		padded += 4 - r
	}
	const eth, iph, udph, boot = 14, 20, 8, 240
	udpLen := udph + boot + padded
	f := make([]byte, eth+iph+udpLen)
	for i := range 6 {
		f[i] = 0xff
	}
	copy(f[6:12], mac[:])
	f[12], f[13] = 0x08, 0x00

	ip := f[eth:]
	ip[0] = 0x45
	ip[1] = 0x10
	be16(ip[2:4], uint16(iph+udpLen))
	ip[8] = 64
	ip[9] = 17
	ip[16], ip[17], ip[18], ip[19] = 255, 255, 255, 255
	be16(ip[10:12], csumIP(ip[:iph]))

	u := ip[iph:]
	be16(u[0:2], 68)
	be16(u[2:4], 67)
	be16(u[4:6], uint16(udpLen))

	b := u[udph:]
	b[0] = op
	b[1] = 1
	b[2] = 6
	be32(b[4:8], xid)
	be16(b[10:12], 0x8000)
	copy(b[28:34], mac[:])
	b[236], b[237], b[238], b[239] = 0x63, 0x82, 0x53, 0x63
	copy(b[boot:], opts)
	return f
}

func dhcpParse(f []byte, xid uint32) (byte, DHCPLease, bool) {
	var lease DHCPLease
	if len(f) < 14+20+8+240 {
		return 0, lease, false
	}
	if f[12] != 0x08 || f[13] != 0x00 {
		return 0, lease, false
	}
	ip := f[14:]
	ihl := int(ip[0]&0x0f) * 4
	if ip[0]>>4 != 4 || ihl < 20 || ip[9] != 17 || len(f) < 14+ihl+8+240 {
		return 0, lease, false
	}
	u := f[14+ihl:]
	if get16(u, 0) != 67 || get16(u, 2) != 68 {
		return 0, lease, false
	}
	b := u[8:]
	if b[0] != 2 || get32(b, 4) != xid {
		return 0, lease, false
	}
	copy(lease.IP[:], b[16:20])
	var msgType byte
	for p := b[240:]; len(p) >= 2; {
		code := p[0]
		if code == 0 {
			p = p[1:]
			continue
		}
		if code == 255 {
			break
		}
		ln := int(p[1])
		if len(p) < 2+ln {
			break
		}
		val := p[2 : 2+ln]
		switch code {
		case 1:
			if ln >= 4 {
				copy(lease.Mask[:], val[:4])
			}
		case 3:
			if ln >= 4 {
				copy(lease.Gateway[:], val[:4])
			}
		case 6:
			if ln >= 4 {
				copy(lease.DNS[:], val[:4])
			}
		case 53:
			if ln == 1 {
				msgType = val[0]
			}
		case 54:
			if ln >= 4 {
				copy(lease.Server[:], val[:4])
			}
		}
		p = p[2+ln:]
	}
	return msgType, lease, msgType != 0
}

func dhcpRequest(mac [6]byte, tries int, abort func() bool) (DHCPLease, bool) {
	var zero DHCPLease
	xid := uint32(0x43334C00) | uint32(timeUsNow()&0xFF)
	rxBuf := make([]byte, 1600)

	var o [8]byte
	opts := make([]byte, 0, 32)
	opts = append(opts, o[:dhcpOpt(o[:], 53, []byte{dhcpDISCOVER})]...)
	opts = append(opts, o[:dhcpOpt(o[:], 55, []byte{1, 3, 6, 15})]...)
	opts = append(opts, 255)

	var offer DHCPLease
	gotOffer := false
	for range tries {
		if abort != nil && abort() {
			return zero, false
		}
		NetifTx(dhcpBuild(1, xid, mac, opts))
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if abort != nil && abort() {
				return zero, false
			}
			if n := NetifRxPop(rxBuf); n > 0 {
				if msg, l, ok := dhcpParse(rxBuf[:n], xid); ok && msg == dhcpOFFER {
					offer = l
					gotOffer = true
					break
				}
			}
			runtime.Gosched()
		}
		if gotOffer {
			break
		}
	}
	if !gotOffer {
		return zero, false
	}

	req := make([]byte, 0, 32)
	req = append(req, o[:dhcpOpt(o[:], 53, []byte{dhcpREQUEST})]...)
	req = append(req, o[:dhcpOpt(o[:], 50, offer.IP[:])]...)
	req = append(req, o[:dhcpOpt(o[:], 54, offer.Server[:])]...)
	req = append(req, 255)

	for range tries {
		if abort != nil && abort() {
			return zero, false
		}
		NetifTx(dhcpBuild(1, xid, mac, req))
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if abort != nil && abort() {
				return zero, false
			}
			if n := NetifRxPop(rxBuf); n > 0 {
				if msg, l, ok := dhcpParse(rxBuf[:n], xid); ok && msg == dhcpACK {
					return l, true
				}
			}
			runtime.Gosched()
		}
	}
	return zero, false
}

func ip4NetOrder(b [4]byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

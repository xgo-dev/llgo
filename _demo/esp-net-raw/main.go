// The esp-net-raw gate sequence: the S31 wifi blob + a bare-metal lwIP
// (OS mode on the wifi OSAL) behind pkg/esp/net's Go API, no ESP-IDF and
// no FreeRTOS anywhere in the link.
//
//	P1     the sys_arch primitive probes (probe.c), lwIP not yet initialized
//	W1-W4  wifi bring-up: init / STA_START / association / Go-DHCP lease
//	G0     RX callback context proof (goroutine, not ISR) from the first frame
//	G1     netif up - ARP resolves the emu gateway 192.168.4.1
//	G2     TCP Dial -> host echo server through the emu NAT, 8 KiB round trip
//	G3     TCP Listen + Accept + SetDeadline semantics
//	G4     UDP round trip (PacketConn shape) + Resolve through the emu DNS
//
// Every line the gates print is fixed text (golden rule), except the lines
// golden/ declares floaters.
package main

import (
	"time"
	_ "unsafe"

	"espnetraw/lwipport"
	"espnetraw/osal"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"espnetraw/netapi"
)

//gcFree runs a full collection and returns the free byte count - the
//temporary heap-pressure probe (removed once the budget question is
//settled).
//
//go:linkname gcFree github.com/xgo-dev/llgo/runtime/internal/runtime/tinygogc.GC
func gcFree() uintptr

func waitEvent(id int32, timeout time.Duration) (osal.Event, bool) {
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-osal.Events():
			if ev.ID == id {
				return ev, true
			}
			println("net-raw: event id=", int(ev.ID))
		case <-deadline:
			return osal.Event{}, false
		}
	}
}

// patternBuf fills the LCG pseudo-random pattern the echo gates verify with
// (an echo cannot pass by accident, and the generator needs no imports).
func patternBuf(n int) []byte {
	b := make([]byte, n)
	s := uint32(0x9E3779B9)
	for i := range b {
		s = s*1664525 + 1013904223
		b[i] = byte(s >> 24)
	}
	return b
}

// chunkGen carries the LCG state for streamed pattern generation: the
// echo gates write and verify in MSS-sized chunks so no whole-payload
// buffer (the largest span in the gate path) is ever allocated - see the
// tcpip_init comment in main on heap spans.
type chunkGen struct {
	s uint32
}

func newChunkGen() *chunkGen { return &chunkGen{s: 0x9E3779B9} }

func (g *chunkGen) fill(b []byte) {
	for i := range b {
		g.s = g.s*1664525 + 1013904223
		b[i] = byte(g.s >> 24)
	}
}

func (g *chunkGen) verify(b []byte) int {
	mismatches := 0
	for i := range b {
		g.s = g.s*1664525 + 1013904223
		if b[i] != byte(g.s>>24) {
			mismatches++
		}
	}
	return mismatches
}

func errText(err error) string {
	if e, ok := err.(*esperr.Error); ok {
		return e.Name
	}
	return err.Error()
}

func main() {
	osal.Boot()
	println("net-raw: boot")
	osal.IntrInit()
	println("net-raw: heap free at boot =", int(gcFree()))

	// ---- P1: sys_arch primitives, before lwIP exists ----
	if rc := lwipport.ProbeRun(); rc != 0 {
		println("net-raw: P1 FAIL rc=", rc)
		return
	}
	println("net-raw: P1 PASS")

	// ---- W1: esp_wifi_init with the OSAL table ----
	if rc := osal.WifiInit(); rc != 0 {
		println("net-raw: W1 FAIL rc=", rc)
		return
	}
	println("net-raw: W1 PASS")
	println("net-raw: heap free after init =", int(gcFree()))

	// ---- W2: STA mode + start + STA_START event ----
	if rc := osal.WifiSetMode(osal.ModeSTA); rc != 0 {
		println("net-raw: W2 FAIL set_mode rc=", rc)
		return
	}
	if rc := osal.WifiStart(); rc != 0 {
		println("net-raw: W2 FAIL start rc=", rc)
		return
	}
	if _, ok := waitEvent(osal.EvStaStart, 15*time.Second); !ok {
		println("net-raw: W2 FAIL no STA_START")
		return
	}
	println("net-raw: W2 PASS")
	// IDF's STA_START default handler registers the netstack buffer
	// callbacks; the ROM esp_wifi_internal_tx refuses to send without it.
	if rc := osal.NetstackRegister(); rc != 0 {
		println("net-raw: netstack reg rc=", int(rc))
	}
	osal.WifiSetPs(0)

	// ---- W3: association with the emu gateway AP (open, no supplicant) ----
	osal.WifiSetSTAConfig("myssid", "")
	if rc := osal.WifiConnect(); rc != 0 {
		println("net-raw: W3 FAIL connect rc=", int(rc))
		return
	}
	if _, ok := waitEvent(osal.EvStaConnected, 20*time.Second); !ok {
		println("net-raw: W3 FAIL no STA_CONNECTED")
		osal.CnxStateDump()
		return
	}
	println("net-raw: W3 PASS (association)")

	// ---- W4: the Go DHCP client leases 192.168.4.2 ----
	// The osal data-plane hooks (single-slot RX mailbox + 4-slot TX pool)
	// serve the DHCP exchange; lwIP re-registers its own hooks below.
	// The osal data-plane hooks (single-slot RX mailbox + 4-slot TX pool)
	// serve the DHCP exchange; lwIP re-registers its own hooks below. The
	// registration rc is informational (the pp accepts the callbacks either
	// way - the wifi demo never gates on it).
	println("net-raw: rx_register rc=", int(osal.RxRegister()),
		"tx_register rc=", int(osal.TxRegister()))
	mac, rc := osal.WifiGetMac(osal.IF_STA)
	if rc != 0 {
		println("net-raw: W4 FAIL get_mac rc=", int(rc))
		return
	}
	ip, ok := osal.DhcpRequest(mac, 6)
	if !ok {
		println("net-raw: W4 FAIL no dhcp lease")
		osal.BlkStats()
		return
	}
	ipStr := u8str(ip)
	println("net-raw: W4 PASS (dhcp ip=" + ipStr + ")")

	// ---- lwIP core + netif bring-up ----
	osal.PeriodicDump(false)
	lwipport.TcpipInit()
	ipBe := netapi.IPv4(ip[0], ip[1], ip[2], ip[3])
	const gwBe = uint32(192) | uint32(168)<<8 | uint32(4)<<16 | uint32(1)<<24
	const maskBe = uint32(255) | uint32(255)<<8 | uint32(255)<<16 | uint32(0)<<24
	if rc := lwipport.NetifUp(ipBe, maskBe, gwBe, &mac); rc != 0 {
		println("net-raw: NETIF FAIL rc=", int(rc))
		return
	}
	println("net-raw: netif up ip=" + ipStr + " gw=192.168.4.1")
	println("net-raw: heap free after netif =", int(gcFree()))

	// ---- G0: the RX context proof lands with the first data frame ----
	// The ARP probe (G1) elicits it. Poll in bounded windows (park, don't
	// spin - the cooperative rule).
	lwipport.ArpProbeStart()
	g1 := false
	for i := 0; i < 50; i++ {
		time.Sleep(200 * time.Millisecond)
		if lwipport.ArpState() == 1 {
			g1 = true
			break
		}
		if i%5 == 4 {
			lwipport.SysStats()
		}
	}
	lwipport.RxCtxDump()
	if !lwipport.RxOk() {
		println("net-raw: G0 FAIL rx context is not goroutine context")
		return
	}
	println("net-raw: G0 PASS (rx callback on the pp goroutine)")
	if !g1 {
		println("net-raw: G1 FAIL no ARP resolution")
		return
	}
	println("net-raw: G1 PASS (arp gw=192.168.4.1)")
	println("net-raw: heap free before G2 =", int(gcFree()))
	lwipport.SysStats()

	// ---- G2: TCP Dial -> host echo, 8 KiB through the NAT ----
	g2()
	// ---- G3: Listen + Accept + deadlines ----
	g3()
	// ---- G4: UDP round trip + Resolve ----
	g4()

	lwipport.RxCtxDump()
	println("net-raw: stats " + lwipport.StatsLine())
	println("net-raw: ALL PASS")
}

// u8str renders the OSAL's [4]byte IP (octets low byte first).
func u8str(ip [4]byte) string {
	digits := "0123456789"
	out := make([]byte, 0, 16)
	for i := 0; i < 4; i++ {
		if i > 0 {
			out = append(out, '.')
		}
		v := uint32(ip[i])
		if v >= 100 {
			out = append(out, digits[v/100])
			out = append(out, digits[v/10%10])
			out = append(out, digits[v%10])
		} else if v >= 10 {
			out = append(out, digits[v/10])
			out = append(out, digits[v%10])
		} else {
			out = append(out, digits[v])
		}
	}
	return string(out)
}

func g2() {
	const n = 8192
	const chunk = 512 // stall-bisection: MSS-size vs round-count
	var buf [chunk]byte
	t0 := time.Now()
	c, err := netapi.Dial(netapi.IPv4(192, 168, 4, 1), 9000, 10000)
	if err != nil {
		println("net-raw: G2 FAIL dial " + errText(err))
		return
	}
	println("net-raw: G2 dial ms=", int(time.Since(t0)/time.Millisecond))
	if err := c.SetDeadline(10000); err != nil {
		println("net-raw: G2 FAIL set_deadline " + errText(err))
		c.Close()
		return
	}
	// Ping-pong the pattern in MSS-sized chunks: write one chunk, read the
	// echoed chunk back, verify. The write-ahead form deadlocks a full
	// echo (both windows fill: our send buffer stalls the peer's mirror
	// write, the peer stops reading, our write never drains), so every
	// chunk round-trips before the next goes out.
	gen := newChunkGen()
	ver := newChunkGen()
	sent, total, bad := 0, 0, 0
	for sent < n {
		m := n - sent
		if m > chunk {
			m = chunk
		}
		gen.fill(buf[:m])
		w, werr := c.Write(buf[:m])
		if werr != nil || w != m {
			println("net-raw: G2 FAIL write at ", sent, "err=", errText(werr))
			c.Close()
			return
		}
		sent += w
		got := 0
		for got < w {
			r, rerr := c.Read(buf[:])
			if r > 0 {
				bad += ver.verify(buf[:r])
				got += r
				total += r
				continue
			}
			println("net-raw: G2 FAIL read at ", total, "err=", errText(rerr))
			println("net-raw: G2 stats " + lwipport.StatsLine())
			lwipport.RxCtxDump()
			c.Close()
			return
		}
	}
	c.Close()
	if bad != 0 || total != n {
		println("net-raw: G2 FAIL mismatches=", bad, "total=", total)
		return
	}
	println("net-raw: G2 PASS (8192 bytes echoed)")
}

func g3() {
	l, err := netapi.Listen(9713)
	if err != nil {
		println("net-raw: G3 FAIL listen " + errText(err))
		return
	}
	// Phase 1: a client goroutine dials the listener over loopback
	// (LWIP_NETIF_LOOPBACK: 127.0.0.1 traffic cycles inside lwIP's looiif,
	// no wifi data plane). The full TCP server path - SYN, handshake,
	// backlog, accept, echo - runs through the socket stack unchanged; the
	// emu's hostfwd cannot deliver inbound to a station-mode guest (the
	// rule targets a firmware's own softAP; observed: the host-side
	// listener accepts instantly but no SYN ever reaches the guest in an
	// 8 s window), so the honest peer here is the firmware itself.
	time.Sleep(500 * time.Millisecond)
	go loopbackDial()
	if err := l.SetDeadline(8000); err != nil {
		println("net-raw: G3 FAIL set_deadline " + errText(err))
		l.Close()
		return
	}
	t0 := time.Now()
	c, aerr := l.Accept()
	dt := int(time.Since(t0) / time.Millisecond)
	if aerr != nil {
		println("net-raw: G3 FAIL accept " + errText(aerr), "ms=", dt)
		l.Close()
		return
	}
	println("net-raw: G3 loopback peer accepted after ms=", dt)
	echo4k(c, "G3")
	// Phase 2: the deadline must bite - a second Accept with a 2 s deadline
	// reports ErrTimeout (the bounded model), not a hang.
	if err := l.SetDeadline(2000); err != nil {
		println("net-raw: G3 FAIL set_deadline 2 " + errText(err))
		l.Close()
		return
	}
	t1 := time.Now()
	_, terr := l.Accept()
	dt1 := int(time.Since(t1) / time.Millisecond)
	if terr != netapi.ErrTimeout {
		println("net-raw: G3 FAIL deadline accept err=", errText(terr), "ms=", dt1)
		l.Close()
		return
	}
	println("net-raw: G3 deadline accept ErrTimeout after ms=", dt1)
	println("net-raw: G3 PASS (accept + deadline)")
	l.Close()
}

func echo4k(c *netapi.TCPConn, tag string) {
	const n = 4096
	const chunk = 1460
	var buf [chunk]byte
	c.SetDeadline(5000)
	gen := newChunkGen()
	sent := 0
	for sent < n {
		m := n - sent
		if m > chunk {
			m = chunk
		}
		gen.fill(buf[:m])
		w, werr := c.Write(buf[:m])
		if werr != nil || w != m {
			println("net-raw: ", tag, " FAIL write at ", sent, "err=", errText(werr))
			c.Close()
			return
		}
		sent += w
	}
	ver := newChunkGen()
	total := 0
	bad := 0
	for total < n {
		r, rerr := c.Read(buf[:])
		if r > 0 {
			bad += ver.verify(buf[:r])
			total += r
			continue
		}
		println("net-raw: ", tag, " FAIL read at ", total, "err=", errText(rerr))
		c.Close()
		return
	}
	c.Close()
	if bad != 0 {
		println("net-raw: ", tag, " FAIL mismatches=", bad)
		return
	}
	println("net-raw: ", tag, " conn echoed 4096 bytes ok")
}

// loopbackDial is the G3 client: dial the firmware's own listener over
// 127.0.0.1 and drain the echo (see g3 for why the peer is loopback).
func loopbackDial() {
	c, err := netapi.Dial(netapi.IPv4(127, 0, 0, 1), 9713, 5000)
	if err != nil {
		println("net-raw: G3 loopback dial err=", errText(err))
		return
	}
	c.SetDeadline(8000)
	const n = 4096
	const chunk = 1460
	var buf [chunk]byte
	gen := newChunkGen()
	sent := 0
	for sent < n {
		m := n - sent
		if m > chunk {
			m = chunk
		}
		gen.fill(buf[:m])
		w, werr := c.Write(buf[:m])
		if werr != nil {
			c.Close()
			return
		}
		sent += w
		got := 0
		for got < w {
			r, rerr := c.Read(buf[:])
			if rerr != nil {
				c.Close()
				return
			}
			got += r
		}
	}
	c.Close()
	println("net-raw: G3 loopback client done (4096 bytes)")
}

func g4() {
	// UDP round trip in the PacketConn shape (DialUDP + WriteTo/ReadFrom)
	// to the host's UDP echo peer through the NAT.
	raddr := &netapi.Addr{IP: netapi.IPv4(192, 168, 4, 1), Port: 9201}
	c, err := netapi.ListenUDP(nil) // unbound datagram socket, ephemeral port
	if err != nil {
		println("net-raw: G4 FAIL dial_udp " + errText(err))
		return
	}
	const n = 512
	msg := patternBuf(n)
	c.SetDeadline(5000)
	if w, werr := c.WriteTo(msg, *raddr); werr != nil || w != n {
		println("net-raw: G4 FAIL write_to ", errText(werr))
		println("net-raw: G4 stats " + lwipport.StatsLine())
		c.Close()
		return
	}
	got := make([]byte, n+64)
	rn, _, rerr := c.ReadFrom(got)
	if rerr != nil {
		println("net-raw: G4 FAIL read_from " + errText(rerr))
		c.Close()
		return
	}
	mismatches := 0
	if rn != n {
		mismatches++
	}
	for i := 0; i < n && i < rn; i++ {
		if got[i] != msg[i] {
			mismatches++
		}
	}
	c.Close()
	if mismatches != 0 {
		println("net-raw: G4 FAIL udp mismatches=", mismatches, "rn=", rn)
		return
	}
	println("net-raw: G4 PASS (udp 512 bytes round trip)")

	// Resolve through the emu DNS forwarder. The emulator answers
	// "localhost" with 127.0.0.1 (the golden pins the name and the address).
	ipr, rerr := netapi.Resolve("localhost")
	if rerr != nil {
		println("net-raw: G4 FAIL resolve " + errText(rerr))
		return
	}
	println("net-raw: G4 resolve localhost=" + ipv4str(ipr))
	println("net-raw: G4 PASS (resolve)")
}

// ipv4str renders the in-memory network-order word (low byte first).
func ipv4str(w uint32) string {
	digits := "0123456789"
	out := make([]byte, 0, 16)
	for i := 0; i < 4; i++ {
		if i > 0 {
			out = append(out, '.')
		}
		v := uint32(w >> (8 * i) & 0xff)
		if v >= 100 {
			out = append(out, digits[v/100], digits[v/10%10], digits[v%10])
		} else if v >= 10 {
			out = append(out, digits[v/10], digits[v%10])
		} else {
			out = append(out, digits[v])
		}
	}
	return string(out)
}

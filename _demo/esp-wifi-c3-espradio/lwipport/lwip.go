// Package lwipport wires bare-metal lwIP 2.2.0 to the C3 espradio data plane
// and provides the llgo_net_* C ABI consumed by pkg/esp/net.
package lwipport

import (
	"sync/atomic"
	"unsafe"

	"esp-wifi-c3-espradio/radio"
)

func init() {
	radio.RegisterNetifHooks(NetifUp, NetifDown)
}

var tcpipStarted atomic.Uint32

//go:linkname cTcpipInit C.llgo_lwip_tcpip_init
func cTcpipInit()

//go:linkname cNetifUp C.llgo_lwip_netif_up
func cNetifUp(ip, mask, gw, dns uint32, mac *uint8) int32

//go:linkname cNetifDown C.llgo_lwip_netif_down
func cNetifDown()

//go:linkname cNetifStats C.llgo_lwip_netif_stats
func cNetifStats(buf *byte, cap int32) int32

// EnsureInit starts the lwIP tcpip thread once.
func EnsureInit() {
	if tcpipStarted.CompareAndSwap(0, 1) {
		cTcpipInit()
	}
}

// NetifUp brings up the STA lwIP netif with the given IPv4 parameters (network
// byte order) and installs the lwIP RX hook on the espradio data plane.
func NetifUp(ip, mask, gw, dns uint32, mac [6]byte) int32 {
	EnsureInit()
	return cNetifUp(ip, mask, gw, dns, &mac[0])
}

// NetifDown detaches the lwIP RX hook (returning RX to the DHCP ring) and marks
// the netif link down.
func NetifDown() {
	if tcpipStarted.Load() != 0 {
		cNetifDown()
	}
}

// StatsLine returns a compact summary of lwIP netif TX/RX counters.
func StatsLine() string {
	var buf [96]byte
	n := cNetifStats(&buf[0], int32(len(buf)))
	if n < 0 {
		return ""
	}
	if int(n) >= len(buf) {
		n = int32(len(buf)) - 1
	}
	return string(buf[:n])
}

var _ = unsafe.Sizeof([6]byte{})

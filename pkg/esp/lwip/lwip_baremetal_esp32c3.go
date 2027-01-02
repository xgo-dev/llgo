//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

// Package lwip provides the bare-metal lwIP 2.2.0 TCP/IP stack and llgo_net_*
// socket C ABI for ESP targets without FreeRTOS or ESP-IDF.
package lwip

// The lwIP 2.2.0 sources are vendored in _src/include and compiled as
// sibling C files. _include holds the bare-metal lwipopts.h; the C3 pool is
// 24 KiB so the static SRAM cost leaves room for the Go GC heap.

// #cgo llgo CFLAGS: -I${SRCDIR}/_src/include -I${SRCDIR}/_include -DLP_SRAM_POOL_BYTES=0u -Wno-unused-but-set-variable -Wno-unused-function -Wno-unused-variable -Wno-address-of-packed-member
import "C"

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

// The per-target LLGoFiles consts live in lwip_files_esp32c3.go and
// lwip_files_esp32s31.go (the s31 build compiles the pool with a smaller
// LP_SRAM_POOL_BYTES; see psram_heap.c).

var (
	tcpipOnce    sync.Once
	tcpipStarted atomic.Uint32
)

func init() {
	radio.RegisterNetifHooks(StaLinkUp, StaLinkDown)
	radio.RegisterAPNetifHooks(APLinkUp, APLinkDown, APLookupLeaseIP)
}

//go:linkname cTcpipInit C.llgo_lwip_tcpip_init
func cTcpipInit()

// Early PSRAM bring-up for the allocation pool (no-op on targets without
// PSRAM): the pool must exist, or the fallback decided, before tcpip_init's
// first allocation - after that point the pool/fallback split becomes
// per-pointer, which lp_free handles but the steady state should not rely
// on.
//
//go:linkname cPsramHeapEnsure C.llgo_lwip_psram_heap_ensure
func cPsramHeapEnsure()

//go:linkname cStaLinkUp C.llgo_lwip_sta_link_up
func cStaLinkUp(mac *uint8) int32

//go:linkname cStaLinkDown C.llgo_lwip_sta_link_down
func cStaLinkDown()

//go:linkname cAPLinkUp C.llgo_lwip_ap_link_up
func cAPLinkUp(mac *uint8) int32

//go:linkname cAPLinkDown C.llgo_lwip_ap_link_down
func cAPLinkDown()

//go:linkname cDHCPSLookupIP C.llgo_dhcps_lookup_ip
func cDHCPSLookupIP(mac *uint8) uint32

//go:linkname cNetifStats C.llgo_lwip_netif_stats
func cNetifStats(buf *byte, cap int32) int32

// EnsureInit starts the lwIP tcpip thread once.
func EnsureInit() {
	cPsramHeapEnsure()
	tcpipOnce.Do(func() {
		cTcpipInit()
		tcpipStarted.Store(1)
	})
}

// StaLinkUp brings up the station netif and starts native lwIP DHCP.
func StaLinkUp(mac [6]byte) int32 {
	EnsureInit()
	return cStaLinkUp(&mac[0])
}

// StaLinkDown detaches RX, stops DHCP, and marks the netif link down.
func StaLinkDown() {
	if tcpipStarted.Load() != 0 {
		cStaLinkDown()
	}
}

// APLinkUp brings up the SoftAP netif (192.168.4.1/24) and starts the DHCP server.
// apNetifEnabled lets a bring-up run attach the soft AP's beacons
// without the lwIP side: the AP-start path currently faults in lwIP's
// tcp_close_shutdown_fin, and a beacon-only AP (the TX loopback probe)
// needs no netif or DHCP server at all.
var apNetifEnabled = true

// SetAPNetifEnabled toggles the SoftAP lwIP attachment.
func SetAPNetifEnabled(v bool) { apNetifEnabled = v }

func APLinkUp(mac [6]byte) int32 {
	if !apNetifEnabled {
		return 0
	}
	EnsureInit()
	return cAPLinkUp(&mac[0])
}

// APLinkDown detaches SoftAP RX, stops the DHCP server, and marks the AP link down.
func APLinkDown() {
	if tcpipStarted.Load() != 0 {
		cAPLinkDown()
	}
}

// APLookupLeaseIP returns the leased IPv4 address (network byte order) for mac, or 0.
func APLookupLeaseIP(mac [6]byte) uint32 {
	if tcpipStarted.Load() == 0 {
		return 0
	}
	return cDHCPSLookupIP(&mac[0])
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

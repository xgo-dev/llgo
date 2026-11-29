// Package lwipport bridges Go to the bare-metal lwIP port (sys_arch.c,
// probe.c, netif_wifi.c, net_glue.c - compiled by this package's LLGoFiles
// together with the vendored lwIP sources). main.go drives the gates
// through these wrappers; pkg/esp/net reaches the same C files through its
// own llgo_net_* linkname layer (net_glue.c), untouched.
package lwipport

import (
	"unsafe"
	_ "unsafe"
)

// ProbeRun executes the P1 sys_arch probes (see probe.c) on the calling
// goroutine and returns a bit set of failed sub-probes (0 = all green).
//
//go:linkname cProbeRun C.llgo_lwip_probe_run
func cProbeRun() int32

func ProbeRun() int32 { return cProbeRun() }

// TcpipInit starts the lwIP OS-mode core: tcpip_init (lwip_init + tcpip
// mbox + the tcpip thread goroutine). Safe before any netif exists.
//
//go:linkname cTcpipInit C.llgo_lwip_tcpip_init
func cTcpipInit()

func TcpipInit() { cTcpipInit() }

// NetifUp adds the wifi station netif through netifapi (the tcpip thread),
// sets it up, registers the pp RX/TX data-plane hooks and installs the
// gateway as DNS server. ip/mask/gw are the network-order words pkg/esp/net
// hands around; mac is the station MAC from osal.WifiGetMac.
//
//go:linkname cNetifUp C.llgo_lwip_netif_up
func cNetifUp(ip, mask, gw uint32, mac *uint8) int32

func NetifUp(ip, mask, gw uint32, mac *[6]byte) int32 {
	return cNetifUp(ip, mask, gw, &mac[0])
}

// ArpProbeStart posts the G1 ARP probe into the tcpip thread (request the
// gateway MAC, re-arm on the lwIP timer every 200 ms until the table
// answers).
//
//go:linkname cArpProbeStart C.llgo_lwip_arp_probe_start
func cArpProbeStart()

func ArpProbeStart() { cArpProbeStart() }

// ArpState reports the G1 probe: 0 = still probing, 1 = gateway resolved.
//
//go:linkname cArpState C.llgo_lwip_arp_state
func cArpState() int32

func ArpState() int32 { return cArpState() }

// RxCtxDump prints the G0 record: the execution context the first RX data
// frame ran in (isr flag, ISR nesting depth, task identity) plus the RX/TX
// counters.
//
//go:linkname cRxCtxDump C.llgo_lwip_rx_ctx_dump
func cRxCtxDump()

func RxCtxDump() { cRxCtxDump() }

// SysStats prints the sys_arch call counters (bring-up observation).
//
//go:linkname cSysStats C.llgo_lwip_sysstats
func cSysStats()

func SysStats() { cSysStats() }

// RxOk reports the G0 verdict: a frame was seen, in goroutine context
// (isr=0 nest=0) - the precondition that makes the int-disable
// sys_arch_protect sound.
//
//go:linkname cRxOk C.llgo_lwip_rx_ok
func cRxOk() int32

func RxOk() bool { return cRxOk() == 1 }

// StatsLine renders the data-plane counters (into the caller's buffer) for
// the per-gate evidence line.
//
//go:linkname cNetifStats C.llgo_lwip_netif_stats
func cNetifStats(buf *byte, cap int32) int32

func StatsLine() string {
	var buf [128]byte
	n := cNetifStats(&buf[0], int32(len(buf)))
	if n < 0 || int(n) >= len(buf) {
		n = int32(len(buf)) - 1
	}
	return string(buf[:n])
}

// Compile-time pin: mac must be a 6-byte array pointer (C copies 6 bytes).
var _ = unsafe.Sizeof([6]byte{})

//go:build llgo && baremetal

// Bare-metal build: the same bodyless llgo_wifi_* externs the llgo.idf build
// binds (wifi_idf.go), resolved by the bare-metal WiFi driver linked into the
// firmware (such as the C3 espradio backend). Mirrors pkg/esp/net/net_baremetal.go.
package wifi

import (
	_ "unsafe" // for go:linkname

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid" // linkname targets; direct calls moved to target bridges
)

//go:linkname glueABI C.llgo_wifi_glue_abi
func glueABI() int32

//go:linkname setup C.llgo_wifi_setup
func setup() int32

//go:linkname eventsRegister C.llgo_wifi_events_register
func eventsRegister() int32

//go:linkname printVersion C.llgo_wifi_print_version
func printVersion() int32

//go:linkname start C.llgo_wifi_start
func start() int32

//go:linkname stop C.llgo_wifi_stop
func stop() int32

//go:linkname setMode C.llgo_wifi_set_mode
func setMode(mode int32) int32

//go:linkname setSTA C.llgo_wifi_set_sta
func setSTA(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32

//go:linkname setAP C.llgo_wifi_set_ap
func setAP(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32

//go:linkname getAPConfig C.llgo_wifi_get_ap_config
func getAPConfig(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32

//go:linkname scanStart C.llgo_wifi_scan
func scanStart(blocking int32) int32

//go:linkname scanFetch C.llgo_wifi_scan_fetch
func scanFetch(out *ApInfo, max int32, count *int32) int32

//go:linkname setPowerSave C.llgo_wifi_set_ps
func setPowerSave(ps int32) int32

//go:linkname getPowerSave C.llgo_wifi_get_ps
func getPowerSave(ps *int32) int32

//go:linkname setMaxTxPower C.llgo_wifi_set_max_tx_power
func setMaxTxPower(qdbm int32) int32

//go:linkname connect C.llgo_wifi_connect
func connect() int32

//go:linkname disconnect C.llgo_wifi_disconnect
func disconnect() int32

//go:linkname promProbe C.llgo_wifi_prom_probe
func promProbe(en int32) int32

//go:linkname rxpolNow C.llgo_wifi_rxpol_now
func rxpolNow() int32

//go:linkname rxpolCapture C.llgo_wifi_rxpol_capture
func rxpolCapture() int32

//go:linkname rxpolForce C.llgo_wifi_rxpol_force
func rxpolForce() int32

// RxPolCapture snapshots the rx filter registers (the hearing shape the
// prescan leaves); RxPolForce replays them during the connect sweep.
func RxPolCapture() { rxpolCapture() }
func RxPolForce()    { rxpolForce() }

//go:linkname scanFill C.llgo_wifi_scan_fill
func scanFill(blocking int32) int32

//go:linkname lastScanNum C.llgo_wifi_last_scan_num
func lastScanNum() int32

// LastScanNum reports the AP count of the most recent ScanFill run
// (0 = the radio heard nothing).
func LastScanNum() int { return int(lastScanNum()) }

// ScanFill runs the prescan config but leaves the results in the blob's
// table so the connect's reuse check finds the pinned BSS and skips its
// inner sweep entirely.
func ScanFill() int32 {
	return scanFill(1)
}

//go:linkname pmForceAwake C.llgo_pm_force_awake
func pmForceAwake(on int32) int32

// PmForceAwake forces the modem state awake (run != 0) and prints the
// pm_is_sleeping state before/after.
func PmForceAwake(on bool) { pmForceAwake(map[bool]int32{false: 0, true: 1}[on]) }

//go:linkname txqProbe C.llgo_txq_probe
func txqProbe() int32

//go:linkname txqKick C.llgo_txq_kick
func txqKick() int32

// TxqKick drains every parked management frame: patches the desc
// template gaps (P[0] bit3, P[4] format bits) and hand-drives the ROM
// ppProcessTxQ per queue - the bare-metal boot has no pp-task wake to
// do it. Returns the number of queues that held a frame.
func TxqKick() int32 { return txqKick() }

// TxqProbe prints the lmacTxFrame gate fields for the six txq records.
func TxqProbe() { txqProbe() }

//go:linkname authPathReport C.llgo_authpath_report
func authPathReport()

// AuthPathReport prints the management-frame submission counters:
// ieee80211_send_mgmt / auth_construct / getmgtframe / ic_tx_pkt.
func AuthPathReport() { authPathReport() }

//go:linkname bssDump C.llgo_bss_dump
func bssDump(tag int32) int32

// BssDump dumps the g_ic region (8x16 words) with a tag, for diffing
// the scan ap list head between the prescan and the post-clear
// connect window.
func BssDump(tag int32) { bssDump(tag) }

//go:linkname codeDump C.llgo_code_dump
func codeDump(addr uint32, words uint32) int32

// CodeDump prints runtime RAM code bytes at addr (the blob's relocated
// functions differ from the flash image).
func CodeDump(addr uint32, words uint32) { codeDump(addr, words) }

//go:linkname intrReseat C.llgo_intr_reseat
func intrReseat() int32

// ReseatMtvt re-seats our CLIC vector table (the ROM re-points it on
// every scan start).
func ReseatMtvt() { intrReseat() }

//go:linkname mtvtDump C.llgo_mtvt_dump
func mtvtDump() int32

// MtvtDump prints the CLIC vector-table slots for the wifi sources.
func MtvtDump() { mtvtDump() }

//go:linkname pwctrlProbe C.llgo_phy_pwctrl_probe
func pwctrlProbe(run int32) int32

// PhyPwctrlProbe optionally runs phy_tx_pwctrl_init standalone (run
// != 0) and prints the FE window words the IDF has and we lack.
func PhyPwctrlProbe(run bool) { pwctrlProbe(map[bool]int32{false: 0, true: 1}[run]) }

//go:linkname setSweepDwell C.llgo_wifi_set_sweep_dwell
func setSweepDwell(ms int32) int32

// SetSweepDwell widens the connect sweep's per-channel dwell so the
// pinned-channel dwell always catches a beacon (the 120ms default is a
// phase lottery whose miss path wedges the blob at scan end).
func SetSweepDwell(ms int) { setSweepDwell(int32(ms)) }

//go:linkname sctxDiff C.llgo_wifi_sctx_diff
func sctxDiff() int32

//go:linkname chmDiff C.llgo_chm_diff
func chmDiff() int32

// ChmDiff prints the channel-manager context words that differ from
// the post-prescan snapshot.
func ChmDiff() { chmDiff() }

// ScanCtxDiff prints the sweep-window scan-context words that differ
// from the post-prescan snapshot.
func ScanCtxDiff() { sctxDiff() }

// RxPolNow takes one RX-policy register sample (records on change).
func RxPolNow() { rxpolNow() }

//go:linkname indicateGates C.llgo_wifi_indicate_gates
func indicateGates() int32

// IndicateGates reads tbl[116]/tbl[119] and the computed frame length.
func IndicateGates() int32 { return indicateGates() }

//go:linkname indicateLen C.llgo_wifi_indicate_len
func indicateLen() int32

// IndicateLen samples the current rx descriptor length (tbl[116]).
func IndicateLen() int32 { return indicateLen() }

//go:linkname rxqState C.llgo_wifi_rxq_state
func rxqState() int32

// RxqState packs {rx-list head (low 21b), live sig17 counter (high 8b)}.
func RxqState() int32 { return rxqState() }

//go:linkname ifaceGate C.llgo_wifi_iface_gate
func ifaceGate(setbits int32) int32

// IfaceGate reads {b48, b49<<8}; setbits != 0 ORs 0x07 into b49.
func IfaceGate(setbits bool) int32 {
    v := int32(0)
    if setbits { v = 1 }
    return ifaceGate(v)
}

//go:linkname scan1004 C.llgo_wifi_scan1004
func scan1004() int32

// Scan1004 reports how many 1004-byte BSS records were allocated.
func Scan1004() int32 { return scan1004() }

//go:linkname promSlot C.llgo_wifi_prom_slot
func promSlot() int32

// PromSlot reads the sniffer callback slot (pTxRx+1028).
func PromSlot() int32 { return promSlot() }

//go:linkname dump1004 C.llgo_osal_dump_1004
func dump1004()

// Dump1004 hex-dumps the allocated scan-record blocks in the arena.
func Dump1004() { dump1004() }

//go:linkname rxpathArm C.llgo_rxpath_arm
func rxpathArm() int32

// RxPathArm installs the counting shims over tbl[119]/tbl[1]/tbl[115].
func RxPathArm() bool { return rxpathArm() == 0 }

//go:linkname rxCensus C.llgo_rx_census_get
func rxCensus() int32

// RxCensus: {target count, other count, target ssid len} beacon census.
func RxCensus() (int, int, int) {
	v := uint32(rxCensus())
	return int(v & 0xfff), int((v >> 12) & 0xfff), int((v >> 24) & 0xff)
}

//go:linkname rxpathCounts C.llgo_rxpath_counts
func rxpathCounts() int32

// RxPathCounts packs {rxdone, post17, discard} call counters.
func RxPathCounts() int32 { return rxpathCounts() }

//go:linkname rxpathArm2 C.llgo_rxpath_arm2
func rxpathArm2() int32

// RxPathArm2 installs the stage-two counting shims (tbl96/tbl207/tbl114).
func RxPathArm2() bool { return rxpathArm2() == 0 }

//go:linkname rxpathCounts2 C.llgo_rxpath_counts2
func rxpathCounts2() int32

// RxPathCounts2 packs {all, tbl207, indicate} call counters.
func RxPathCounts2() int32 { return rxpathCounts2() }

//go:linkname promCycleForce C.llgo_wifi_prom_cycle_force
func promCycleForce() int32

// PromCycleForce runs the prom cycle with the g_ic+503 latch cleared,
// so the wifi_hw_start + ic_set_vif sequence actually re-executes.
func PromCycleForce() { promCycleForce() }

//go:linkname promCycle C.llgo_wifi_prom_cycle
func promCycle() int32

// PromCycle toggles promiscuous ON/OFF without registering any
// callback; the OFF leg restores the station rx config.
func PromCycle() { promCycle() }

//go:linkname wifiReboot C.llgo_wifi_reboot
func wifiReboot() int32

// Reboot restarts the MCU (the rx activation is a per-boot lottery).
func Reboot() { wifiReboot() }

//go:linkname postHistDump C.llgo_post_hist_dump
func postHistDump()

// PostHistDump prints the pp_post per-signal post histogram.
func PostHistDump() { postHistDump() }

//go:linkname post5 C.llgo_wifi_post5
func post5() int32

// Post5 reports {pp_post(5) count, total pp_post count}.
func Post5() int32 { return post5() }

//go:linkname kickTimer C.llgo_wifi_kick_timer
func kickTimer() int32

// KickTimer re-posts the pp timer tick (sig7) manually.
func KickTimer() { kickTimer() }

//go:linkname kickStats C.llgo_wifi_kick_stats
func kickStats() int32

// KickStats reports {kick calls, bad-info kicks}.
func KickStats() int32 { return kickStats() }

//go:linkname rearmTimer C.llgo_wifi_rearm_timer
func rearmTimer() int32

// RearmTimer restarts the pp sys timer after a scan disarmed it.
func RearmTimer() bool { return rearmTimer() == 0 }

//go:linkname nanCbKill C.llgo_wifi_nan_cb_kill
func nanCbKill() int32

// NanCbKill nulls the NAN slot-check callback (STA mode: no NAN).
func NanCbKill() int32 { return nanCbKill() }

//go:linkname nanPatch C.llgo_wifi_nanpatch
func nanPatch() int32

// NanPatch forces wDev_isNANPktInValidSlot to return false.
func NanPatch() int32 { return nanPatch() }

//go:linkname forceTx C.llgo_wifi_force_tx
func forceTx(q int32) int32

// ForceTx re-submits the parked frame of queue q through lmacTxFrame.
func ForceTx(q int32) int32 { return forceTx(q) }

//go:linkname slotDump C.llgo_wifi_slot_dump
func slotDump()

// SlotDump hexdumps all six sw-txq slot structs.
func SlotDump() { slotDump() }

//go:linkname idfDiffFix C.llgo_wifi_idf_diff_fix
func idfDiffFix() int32

// IdfDiffFix fills tbl[136] and the MAC 0x40a8/0x40ac config.
func IdfDiffFix() bool { return idfDiffFix() == 0 }

//go:linkname scanPassive C.llgo_wifi_scan_passive
func scanPassive(en int32) int32

// ScanPassive switches the explicit scan to long passive dwell.
func ScanPassive(en bool) { scanPassive(map[bool]int32{false: 0, true: 1}[en]) }

//go:linkname txqLive C.llgo_wifi_txq_live
func txqLive(out *uint32, max int32) int32

// TxqLive returns frames q0..q5 and txop status q0..q4 in one call.
func TxqLive() string {
	var v [12]uint32
	if txqLive(&v[0], 12) != 0 {
		return ""
	}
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

//go:linkname vifFix C.llgo_wifi_vif_fix
func vifFix() int32

// VifFix trims the wDevCtrl vif mask to station-only.
func VifFix() int32 { return vifFix() }

//go:linkname modemGrant C.llgo_wifi_modem_grant
func modemGrant() int32

// ModemGrant calls pm_mac_try_enable_modem_state directly.
func ModemGrant() int32 { return modemGrant() }

// TimerStats prints the OSAL timer service counters (fires, lateness).
func TimerStats() { bluedroidTimerStats() }

//go:linkname timerFunc C.llgo_wifi_timer_func
func timerFunc() int32

// TimerFunc reads g_timer_func (the sig7 processing gate).
func TimerFunc() int32 { return timerFunc() }

//go:linkname configFunc C.llgo_wifi_config_func
func configFunc() int32

// ConfigFunc packs {g_config_func==NULL, funcs[89], live sig counts}.
func ConfigFunc() int32 { return configFunc() }

//go:linkname ifaceBytes C.llgo_wifi_iface_bytes
func ifaceBytes() int32

// IfaceBytes reads wDevCtrl+0x31..33 (the interface-enabled bytes).
func IfaceBytes() int32 { return ifaceBytes() }

//go:linkname lmacIdle C.llgo_wifi_lmac_idle
func lmacIdle() int32

//go:linkname descResetFlag C.llgo_wifi_desc_reset_flag
func descResetFlag() int32

// LmacIdle mirrors the ROM lmacIsIdle gate that ppProcessTxQ checks.
func LmacIdle() int32 { return lmacIdle() }

// DescResetFlag reads the marker wifi_reset_mac wrote at init.
func DescResetFlag() int32 { return descResetFlag() }

//go:linkname ppsig6 C.llgo_wifi_ppsig6
func ppsig6() int32

//go:linkname ppsigClear C.llgo_wifi_ppsig_clear
func ppsigClear() int32

// PpSig6 reads the pp_post pending-counter byte for signal 6 (RX path).
func PpSig6() int32 { return ppsig6() }

// PpSigClear zeroes the pp_post pending counters (wedge recovery probe).
func PpSigClear() { ppsigClear() }

//go:linkname rxpolArm C.llgo_wifi_rxpol_arm
func rxpolArm(on int32) int32

//go:linkname rxpolDump C.llgo_wifi_rxpol_dump
func rxpolDump() int32

// RxPolArm starts/stops the RX-policy register sampler (sampled from the
// blob's high-frequency _get_time calls; records transitions only).
func RxPolArm(on bool) { rxpolArm(map[bool]int32{false: 0, true: 1}[on]) }

// RxPolDump prints the recorded RX-policy transitions and disarms.
func RxPolDump() { rxpolDump() }

//go:linkname txStateDump C.llgo_wifi_txstate_dump
func txStateDump() int32

// TxStateDump prints the pp TX-engine RAM state (pp_wdev_funcs slots,
// per-queue instance entries with their descriptor words, and the
// wait-eb chain) so a stalled transmit pinpoints its failing
// precondition. Safe to call from any context: reads RAM only.
func TxStateDump() { txStateDump() }

//go:linkname txProbe C.llgo_wifi_tx_probe
func txProbe() int32

//go:linkname lockBSSID C.llgo_wifi_lock_bssid
func lockBSSID(bssid *uint8, channel int32) int32

//go:linkname directConnect C.llgo_bss_direct_connect
func directConnect(bssid *uint8, channel int32) int32

//go:linkname setMgmtRate C.llgo_wifi_set_mgmt_rate
func setMgmtRate(rate int32) int32

//go:linkname txdoneCounts C.llgo_wifi_txdone_counts
func txdoneCounts() int32

// TxDoneCounts returns (calls<<8)|ok since boot - the pp-layer TX
// completion counters.
func TxDoneCounts() int { return int(txdoneCounts()) }

//go:linkname keepAwake C.llgo_wifi_keepawake
func keepAwake(en int32) int32

// KeepAwake forces the modem domains out of sleep gating (experiment).
func KeepAwake(en bool) { keepAwake(map[bool]int32{false: 0, true: 1}[en]) }

// SetMgmtRate pins the station TX rate for management frames
// (0 = WIFI_PHY_RATE_1M_L, 1 Mbps DSSS long preamble).
func SetMgmtRate(rate int) error { return errOf(setMgmtRate(int32(rate))) }

//go:linkname ratecbInstall C.llgo_wifi_ratecb_install
func ratecbInstall() int32

// RateCbInstall registers the pp TX-path recon callback (s31_wifi.c).
func RateCbInstall() { ratecbInstall() }

//go:linkname txdoneInstall C.llgo_wifi_txdone_install
func txdoneInstall() int32

// TxDoneInstall registers the pp tx-done recon callback (s31_wifi.c).
func TxDoneInstall() { txdoneInstall() }

// LockBSSID pins the next SetSTA config to a scanned BSSID+channel so the
// connect path skips its (currently broken) inner channel sweep.
func LockBSSID(bssid [6]uint8, channel int) {
	lockBSSID(&bssid[0], int32(channel))
}

// DirectConnect captures the prescan bss record for bssid from the
// blob's ap list and hands it straight to cnx_connect_to_bss (the same
// entry the scan-match path uses) - auth goes out with no sweep.
// Returns the blob's rc, or a negative capture code: -1 not found,
// -2 broken list, -3 anchor not consumed, -4 station node missing.
func DirectConnect(bssid [6]uint8, channel int) int32 {
	return directConnect(&bssid[0], int32(channel))
}

//go:linkname bssListHas C.llgo_bss_list_has
func bssListHas(bssid *uint8) int32

// BssListHas reports whether bssid is in the blob's scan ap list. Unlike
// ScanFetch it is read-only and leaves the table intact for DirectConnect.
func BssListHas(bssid [6]uint8) bool {
	return bssListHas(&bssid[0]) != 0
}

// TxProbe pushes one raw probe request (our MAC, broadcast dst) through
// the blob's esp_wifi_80211_tx; the AP's unicast answer shows up in the
// promiscuous tap if the TX engine is alive.
func TxProbe() { n := txProbe(); println("[wifi] tx probe sent", n) }

// BlockStats and TaskStats surface the bluedroid OSAL's blocking/queue
// and per-task counters for the wifi bring-up diagnostics.
func BlockStats() { bluedroidBlkStats() }
func TaskStats() { bluedroidTaskStats() }

//go:linkname bluedroidBlkStats github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid.BlkStats
func bluedroidBlkStats()

//go:linkname bluedroidTaskStats github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid.TaskStats
func bluedroidTaskStats()

//go:linkname bluedroidSigHist github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid.SigHistDump
func bluedroidSigHist()

// SigHistDump prints the per-signal consumption histogram (Go side).
func SigHistDump() { bluedroidSigHist() }

// AuthTimerStretch widens the blob's 1000 ms AUTH-state timer to 10 s
// (the auth response lands ~2.1 s after the auth frame). Off by default.
func AuthTimerStretch(on bool) { bluedroidAuthTimerStretchSet(on) }

//go:linkname bluedroidAuthTimerStretchSet github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid.AuthTimerStretchSet
func bluedroidAuthTimerStretchSet(on bool)

// PromProbe toggles the auth-phase promiscuous tap (see s31_wifi.c): while
// enabled, every management frame reaches the console with its subtype,
// both MACs, and RSSI - the auth-response hunt evidence.
func PromProbe(en bool) {
	if en {
		println("[wifi] prom probe on")
	}
	promProbe(map[bool]int32{false: 0, true: 1}[en])
}

// ScratchMark/PoolReset bridge the bluedroid SRAM scratch watermark: the
// ladder resets to the mark before each round to reclaim the per-scan
// buffers the blob abandons without freeing.
func ScratchMark() uint32 { return bluedroidPoolMark() }
func PoolReset(off uint32) { bluedroidPoolReset(off) }
func SramHistReset() { bluedroidSramHistReset() }

//go:linkname getIP C.llgo_wifi_get_ip
func getIP() uint32

//go:linkname getAPIP C.llgo_wifi_get_ap_ip
func getAPIP(ip *uint32) int32

//go:linkname apStaList C.llgo_wifi_ap_sta_list
func apStaList(out *Station, max int32, count *int32) int32

//go:linkname maxSTA C.llgo_wifi_max_sta
func maxSTA() int32

//go:linkname deauthSta C.llgo_wifi_deauth_sta
func deauthSta(mac *uint8) int32

//go:linkname defaultSTA C.llgo_wifi_default_sta
func defaultSTA(ssid *uint8, ssidMax int32, ssidLen *int32,
	pass *uint8, passMax int32, passLen *int32)

//go:linkname finish C.llgo_wifi_finish
func finish()

//go:linkname heapFree C.llgo_wifi_heap_free
func heapFree() uint32

//go:linkname heapMin C.llgo_wifi_heap_min
func heapMin() uint32

//go:linkname heapInternalFree C.llgo_wifi_heap_internal_free
func heapInternalFree() uint32

//go:linkname heapSpiramFree C.llgo_wifi_heap_spiram_free
func heapSpiramFree() uint32

//go:linkname poll C.llgo_wifi_poll
func poll(kind *int32, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32

//go:linkname gosched github.com/xgo-dev/llgo/runtime/internal/runtime.Gosched
func gosched()

//go:linkname getMAC C.llgo_wifi_get_mac
func getMAC(out *uint8) int32

//go:build llgo && baremetal && esp32s31

package wifi

import (
	_ "unsafe" // for go:linkname

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid" // linkname targets for the OSAL diagnostics
)

// S31-only WiFi bring-up probes and diagnostics. They bind C symbols that
// exist only in the esp32s31 driver glue (s31_wifi.c and the bluedroid OSAL),
// so they are kept out of the shared bare-metal ABI file.

//go:linkname promProbe C.llgo_wifi_prom_probe
func promProbe(en int32) int32

//go:linkname rxpolNow C.llgo_wifi_rxpol_now
func rxpolNow() int32

//go:linkname rxpolForce C.llgo_wifi_rxpol_force
func rxpolForce() int32

// RxPolForce replays the rx filter registers (the hearing shape the prescan
// leaves) during the connect sweep.
func RxPolForce() { rxpolForce() }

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

// TxqProbe prints the lmacTxFrame gate fields for the six txq records.
func TxqProbe() { txqProbe() }

//go:linkname authPathReport C.llgo_authpath_report
func authPathReport()

// AuthPathReport prints the management-frame submission counters:
// ieee80211_send_mgmt / auth_construct / getmgtframe / ic_tx_pkt.
func AuthPathReport() { authPathReport() }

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
	if setbits {
		v = 1
	}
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
func RxCensus() (int, int, int) { return decodeRxCensus(uint32(rxCensus())) }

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

//go:linkname slotDump C.llgo_wifi_slot_dump
func slotDump()

// SlotDump hexdumps all six sw-txq slot structs.
func SlotDump() { slotDump() }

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
	return formatTxqLive(v)
}

//go:linkname modemGrant C.llgo_wifi_modem_grant
func modemGrant() int32

// ModemGrant calls pm_mac_try_enable_modem_state directly.
func ModemGrant() int32 { return modemGrant() }

// TimerStats prints the OSAL timer service counters (fires, lateness).
func TimerStats() { bluedroidTimerStats() }

// BlockDiag turns on the bluedroid OSAL slow-block diagnostics ([stuck]
// lines naming the primitive, handle and task identity of a parked task).
func BlockDiag(on bool) { bluedroidBlockDiag(on) }

//go:linkname bluedroidBlockDiag github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid.SetBlockDiag
func bluedroidBlockDiag(on bool)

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

// PpSig6 reads the pp_post pending-counter byte for signal 6 (RX path).
func PpSig6() int32 { return ppsig6() }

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
// and per-task counters for the wifi bring-up diagnostics. They are on-demand
// probes, independent of SetDebug (which toggles the periodic automatic
// dumps: TaskStats + SigHistDump every 512 polls and the TXQ pump trace).
func BlockStats() { bluedroidBlkStats() }
func TaskStats()  { bluedroidTaskStats() }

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

// ScratchMark bridges the bluedroid SRAM scratch watermark: the ladder
// resets to the mark before each round to reclaim the per-scan buffers the
// blob abandons without freeing.
func ScratchMark() uint32 { return bluedroidPoolMark() }
func SramHistReset()      { bluedroidSramHistReset() }

//go:linkname sramProbe C.llgo_sram_probe
func sramProbe(size, rounds uint32) uint32

// SramProbe drives the SRAM pool recycler directly: rounds of a
// malloc_internal(size)+free round trip, the shape the blob's TX ebs take
// (size 1694 asks the pool for 2462 bytes with the 0x300 pad). Returns the
// failed allocation count; 0 means every round came back out of the pool.
func SramProbe(size, rounds uint32) uint32 { return sramProbe(size, rounds) }

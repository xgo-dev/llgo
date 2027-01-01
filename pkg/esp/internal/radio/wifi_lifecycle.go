//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import "time"

// The thin per-target half of the WiFi lifecycle is a set of build-tag
// selected hooks rather than a package-level interface value: this package is
// only blank-imported by pkg/esp/wifi, and the bare-metal image omits
// radio.init, so a non-constant global such as an interface table would stay
// nil. Hardware clocks, ISR setup, blob/supplicant bring-up and the
// start-phase settle timing stay in the target file; the CAS/rollback and
// shared mode/country/PS/TX-gate ordering live here.

// Enable brings up the WiFi hardware and closed-source driver once.
func Enable(logLevel uint32) int32 {
	if !wifiEnabled.CompareAndSwap(0, 1) {
		return 0
	}
	targetEnsureBoot()
	targetInstallRadioHooks()
	targetPreInit(logLevel)
	if rc := targetInitDriver(); rc != 0 {
		wifiEnabled.Store(0)
		return rc
	}
	targetPostInit()
	return 0
}

// Start configures STA mode if unset, starts the radio, settles ROM pointers
// and opens the lwIP TX gate. The settle-pass count and whether wifiStarted is
// published before or after the settle are target timing choices and are kept
// in the target implementation.
func Start() int32 {
	mode := wifiMode.Load()
	if mode != 0 && mode != 1 && !targetAllowAP() {
		// Do not accept clients until the AP authentication path has entropy.
		return espErrNotSupported
	}
	if mode == 0 {
		if rc := cStartSTAMode(); rc != 0 {
			return rc
		}
		wifiMode.Store(1)
	}
	cSetCountryEU()
	if rc := cEspWiFiStart(); rc != 0 {
		return rc
	}
	if ps := psMode.Load(); ps != 0 {
		cSetPS(ps)
	}
	before := targetStartedBeforeSettle()
	if before {
		wifiStarted.Store(1)
	}
	for range targetStartSettlePasses() {
		pumpSched()
		time.Sleep(2 * time.Millisecond)
		cSaveRomPtrs()
		if cRomPtrsReady() != 0 {
			break
		}
	}
	cSaveRomPtrs()
	if !before {
		wifiStarted.Store(1)
	}
	cNetifSetTxEnabled(1)
	netifState.SetTxEnabled(true)
	return 0
}

// MAC returns the station interface MAC address.
func MAC() ([6]byte, int32) {
	var mac [6]byte
	rc := cNetifGetMAC(&mac[0])
	return mac, rc
}

//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import "time"

// wifiTarget is the thin per-target half of the WiFi lifecycle. Hardware
// clocks, ISR setup, blob/supplicant bring-up and the start-phase settle
// timing stay in the target implementation; the CAS/rollback and shared
// mode/country/PS/TX-gate ordering live here.
type wifiTarget interface {
	ensureBoot()
	preInit(logLevel uint32)
	initDriver() int32
	postInit()
	startSettlePasses() int
	startedBeforeSettle() bool
}

// Enable brings up the WiFi hardware and closed-source driver once.
func Enable(logLevel uint32) int32 {
	if !wifiEnabled.CompareAndSwap(0, 1) {
		return 0
	}
	t := wifiTargetOps
	t.ensureBoot()
	t.preInit(logLevel)
	if rc := t.initDriver(); rc != 0 {
		wifiEnabled.Store(0)
		return rc
	}
	t.postInit()
	return 0
}

// Start configures STA mode if unset, starts the radio, settles ROM pointers
// and opens the lwIP TX gate. The settle-pass count and whether wifiStarted is
// published before or after the settle are target timing choices and are kept
// in the target implementation.
func Start() int32 {
	if wifiMode.Load() == 0 {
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
	t := wifiTargetOps
	before := t.startedBeforeSettle()
	if before {
		wifiStarted.Store(1)
	}
	for range t.startSettlePasses() {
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
	return 0
}

// MAC returns the station interface MAC address.
func MAC() ([6]byte, int32) {
	var mac [6]byte
	rc := cNetifGetMAC(&mac[0])
	return mac, rc
}

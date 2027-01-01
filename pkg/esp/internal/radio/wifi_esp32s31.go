//go:build llgo && baremetal && esp32s31

package radio

import (
	"runtime"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
)

func timeUsNow() uint64 {
	return uint64(time.Now().UnixMicro())
}

func targetAllowAP() bool { return true }

func targetEnsureBoot() { bluedroid.EnsureBoot() }

func targetSetDebug(on bool) {
	if on {
		cS31HotTrace(1)
	} else {
		cS31HotTrace(0)
	}
}

// Promiscuous-capture target adapter for the S31 RF/sniffer implementation.
func targetPromiscuousBegin(channel int32) int32 { return cSniffBegin(channel) }
func targetPromiscuousEnd() int32                { return cSniffEnd() }
func targetPromiscuousCycle() int32              { return cPromCycle() }
func targetPromiscuousCount() uint32             { return cSniffCount() }

// targetInstallRadioHooks installs the S31-specific Bluedroid bridges before
// the WiFi driver starts: the blob's association/auth timeout timer
// addresses, the PP instance-table filler, periodic OSAL stats, and the
// event-post callback that feeds the shared radio event entry. The shared
// lifecycle calls this after EnsureBoot and before targetPreInit.
func targetInstallRadioHooks() {
	bluedroid.SetConnTimeoutCallbacks(cAssocTimeoutAddr, cAuthTimeoutAddr)
	bluedroid.SetPPInstFillHook(cPPInstFill)
	radioStatsHook = func() {
		if radioDebug {
			bluedroid.TaskStats()
			bluedroid.SigHistDump()
		}
	}
	bluedroid.RegisterEventPostHook(func(id int32, data uintptr, size uintptr) {
		_ = size
		handleRadioEvent(id, unsafe.Pointer(data))
	})
}

// targetPreInit is empty on S31: the hardware/blob bring-up lives in
// targetInitDriver (cS31WiFiInit), while the Bluedroid bridge installation
// above runs from targetInstallRadioHooks in the shared lifecycle.
func targetPreInit(logLevel uint32) {
	_ = logLevel
}

// targetStartScheduler/targetDrainISR are no-ops on S31: Bluedroid's timer
// service and the OSAL adapters drive the scheduler and drain their C rings.
func targetStartScheduler() {}
func targetDrainISR()       {}

func targetPumpSched() {
	runtime.Gosched()
}

func targetInitDriver() int32 { return cS31WiFiInit() }

func targetPostInit() {
	txqPumpHook = func() int32 {
		v0 := cCnt23()
		rc := cTxqPumpPoll()
		v1 := cCnt23()
		if v0 != lastCnt23 || v1 != lastCnt23 {
			lastCnt23 = v1
			if radioDebug {
				println("[b23] go pre=", v0, " post=", v1)
			}
		}
		return rc
	}
}

// The S31 path publishes wifiStarted before the settle loop. The settle loop
// lets the blob finish posting start-phase ROM pointers before opening the
// lwIP TX gate; leaving it later would drop the first DHCP DISCOVER.
func targetStartSettlePasses() int    { return connectSettleMaxPasses }
func targetStartedBeforeSettle() bool { return true }

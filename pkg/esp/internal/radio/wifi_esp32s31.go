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

func pumpSched() {
	runtime.Gosched()
}

type s31Target struct{}

func (s31Target) ensureBoot() { bluedroid.EnsureBoot() }

func (s31Target) preInit(logLevel uint32) {
	_ = logLevel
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

func (s31Target) initDriver() int32 { return cS31WiFiInit() }

func (s31Target) postInit() {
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
func (s31Target) startSettlePasses() int    { return connectSettleMaxPasses }
func (s31Target) startedBeforeSettle() bool { return true }

var wifiTargetOps wifiTarget = s31Target{}

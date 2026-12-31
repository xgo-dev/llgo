//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package radio

import (
	"time"
	"unsafe"
)

const postStartMaxPasses = 40

// CheckPrevException prints any trap record preserved across reset in RTC memory.
func CheckPrevException() {
	cCheckRTCExc()
}

type c3s3Target struct{}

func (c3s3Target) ensureBoot() {}

func (c3s3Target) preInit(logLevel uint32) {
	cISRTablesInit()
	if !schedStarted {
		startSchedTicker()
	}
	time.Sleep(schedTickerMs * time.Millisecond)

	cInitHardware()
	cEnsureOSIPtr()
	cEnableWiFiISR()
	cWiFiIntRaisePriority()
	cPrewireWiFiInterrupts()
	cEventRegisterDefaultCB()
	cSetBlobLogLevel(logLevel)

	mask := cIntDisable()
	cHalInitClocks()
	cIntRestore(mask)
}

func (c3s3Target) initDriver() int32 { return cWiFiInit() }

func (c3s3Target) postInit() {
	cWiFiInitCompleted()
	cWiFiIntToLevel()
	wifiInitDone.Store(1)
	schedOnce()
	cNetifInitNetstackCB()
}

func (c3s3Target) startSettlePasses() int    { return postStartMaxPasses }
func (c3s3Target) startedBeforeSettle() bool { return false }

var wifiTargetOps wifiTarget = c3s3Target{}

//export espradio_on_wifi_event
func espradio_on_wifi_event(eventID int32, data unsafe.Pointer) {
	handleRadioEvent(eventID, data)
}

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

func targetEnsureBoot() {}

func targetInstallRadioHooks() {}

func targetPreInit(logLevel uint32) {
	cISRTablesInit()
	startScheduler()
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

func targetInitDriver() int32 { return cWiFiInit() }

func targetPostInit() {
	cWiFiInitCompleted()
	cWiFiIntToLevel()
	wifiInitDone.Store(1)
	schedOnce()
	cNetifInitNetstackCB()
}

func targetStartSettlePasses() int    { return postStartMaxPasses }
func targetStartedBeforeSettle() bool { return false }

//export espradio_on_wifi_event
func espradio_on_wifi_event(eventID int32, data unsafe.Pointer) {
	handleRadioEvent(eventID, data)
}

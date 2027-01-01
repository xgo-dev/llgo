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

func targetAllowAP() bool { return false }

func targetEnsureBoot() {}

func targetInstallRadioHooks() {}

func targetSetDebug(on bool) { _ = on }

// Promiscuous-capture target adapter for the C3/S3 PHY/sniff implementation.
func targetPromiscuousBegin(channel int32) int32 { return cSniffBegin(uint8(channel)) }
func targetPromiscuousEnd() int32                { return cSniffEnd() }
func targetPromiscuousCycle() int32              { return 0 }
func targetPromiscuousCount() uint32             { return cSniffCount() }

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

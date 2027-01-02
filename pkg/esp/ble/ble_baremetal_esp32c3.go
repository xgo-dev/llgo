//go:build llgo && baremetal && esp32c3flash

package ble

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/nimble"
	_ "unsafe"
)

//go:linkname cStartHost C.llgo_ble_start
func cStartHost() int32

func bleEnsureBoot() {}

func bleTaskDelay(ticks uint32) { cVTaskDelay(ticks) }

func preInitHost() int32 {
	bleEnsureBoot()
	return cInitHost()
}

func initHost() int32 {
	return cStartHost()
}

// Controller sleep (BTDM sleep mode 1, main XTAL LP clock): the NimBLE
// controller sleeps between BLE events and the host side of the handshake in
// pkg/esp/internal/nimble owns the wake-up timer and the NoLightSleep lock.
func sleepControllerEnabled() bool { return true }

//go:linkname cStartSleepTimer github.com/xgo-dev/llgo/pkg/esp/internal/nimble.StartSleepTimer
func cStartSleepTimer()

//go:linkname cStopSleepTimer github.com/xgo-dev/llgo/pkg/esp/internal/nimble.StopSleepTimer
func cStopSleepTimer()

//go:linkname cSetSleepHooks github.com/xgo-dev/llgo/pkg/esp/internal/nimble.SetSleepLockHooks
func cSetSleepHooks(acquire, release func() error)

//go:linkname cSetSleepHold github.com/xgo-dev/llgo/pkg/esp/internal/nimble.SetSleepHold
func cSetSleepHold(on bool)

func startSleepTimer() { cStartSleepTimer() }
func stopSleepTimer()  { cStopSleepTimer() }
func setSleepHooks(acquire, release func() error) {
	cSetSleepHooks(acquire, release)
}
func setSleepHold(on bool) { cSetSleepHold(on) }

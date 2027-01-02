//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// The register-level Main Watchdog Timer backend: TIMG0 MWDT0 through the
// volatile mmio accessors. Every sequence unlocks the TIMG write-protect
// register with the magic key, writes, and re-locks, the same pattern the
// IDF driver uses.
//
// # No lock
//
// The old branch serialized these entry points with sync.Mutex. The dev
// baremetal runtime does not provide the semaphore hooks sync.Mutex lowers to
// (internal/sync.runtime_SemacquireMutex), and the watchdog sequences contain
// no scheduling point: on the cooperative single-core scheduler a goroutine
// cannot be preempted between the unlock and the re-lock. The userArmed word
// stays atomic because the C-side weak hook llgo_wdt_user_armed may be
// called from logic outside Go (the radio glue asks it whether the
// application owns the watchdog).
package wdt

import (
	"sync/atomic"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

var userArmed atomic.Uint32

// llgo_wdt_user_armed reports whether the application armed the watchdog.
// C code can resolve it weakly without linking this package.
//
//export llgo_wdt_user_armed
func llgo_wdt_user_armed() int32 {
	return int32(userArmed.Load())
}

func hwEnable(timeoutMs uint32) int32 {
	hwInitClock()
	userArmed.Store(1)
	mmio.Write32(timg0Base+regWDTWProtect, wdtWriteKey)
	mmio.Write32(timg0Base+regWDTConfig0, encodeConfig0(false, 0))
	mmio.Write32(timg0Base+regWDTConfig1, encodeConfig1(wdtPrescaleChip))
	mmio.Write32(timg0Base+regWDTConfig2, timeoutTicks(timeoutMs))
	mmio.Write32(timg0Base+regWDTConfig0, encodeConfig0(true, wdtClockFlags))
	mmio.Write32(timg0Base+regWDTFeed, 1)
	mmio.Write32(timg0Base+regWDTWProtect, 0)
	return 0
}

func hwFeed() {
	mmio.Write32(timg0Base+regWDTWProtect, wdtWriteKey)
	mmio.Write32(timg0Base+regWDTFeed, 1)
	mmio.Write32(timg0Base+regWDTWProtect, 0)
}

func hwDisable() {
	userArmed.Store(0)
	mmio.Write32(timg0Base+regWDTWProtect, wdtWriteKey)
	mmio.Write32(timg0Base+regWDTConfig0, encodeConfig0(false, 0))
	mmio.Write32(timg0Base+regWDTWProtect, 0)
}

func hwEnabled() bool {
	return (mmio.Read32(timg0Base+regWDTConfig0) & wdtEnBit) != 0
}

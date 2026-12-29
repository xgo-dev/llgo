//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

package wdt

import (
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

var (
	wdtMu     sync.Mutex
	userArmed atomic.Uint32
)

//export llgo_wdt_user_armed
func llgo_wdt_user_armed() int32 {
	return int32(userArmed.Load())
}

func hwEnable(timeoutMs uint32) int32 {
	wdtMu.Lock()
	defer wdtMu.Unlock()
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
	wdtMu.Lock()
	defer wdtMu.Unlock()
	mmio.Write32(timg0Base+regWDTWProtect, wdtWriteKey)
	mmio.Write32(timg0Base+regWDTFeed, 1)
	mmio.Write32(timg0Base+regWDTWProtect, 0)
}

func hwDisable() {
	wdtMu.Lock()
	defer wdtMu.Unlock()
	userArmed.Store(0)
	mmio.Write32(timg0Base+regWDTWProtect, wdtWriteKey)
	mmio.Write32(timg0Base+regWDTConfig0, encodeConfig0(false, 0))
	mmio.Write32(timg0Base+regWDTWProtect, 0)
}

func hwEnabled() bool {
	return (mmio.Read32(timg0Base+regWDTConfig0) & wdtEnBit) != 0
}

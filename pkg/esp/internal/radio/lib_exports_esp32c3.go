//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package radio

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
)

// Gap-fillers required by libnet80211.a / libwpa_supplicant.a (ported from espradio/lib.go).

//export __wrap_gettimeofday
func __wrap_gettimeofday(tv, tz unsafe.Pointer) int32 {
	if tv != nil {
		us := timeUsNow()
		*(*uint64)(tv) = us / 1_000_000
		*(*uint32)(unsafe.Add(tv, 8)) = uint32(us % 1_000_000)
	}
	return 0
}

func blobSleep(d time.Duration) {
	if cInHWISR() {
		return
	}
	ns := int64(max(d, time.Millisecond))
	if vendortask.Sleep(ns) {
		return
	}
	rtCgoCallbackSleep(ns)
}

//export __wrap_sleep
func __wrap_sleep(secs uint32) uint32 {
	blobSleep(time.Duration(secs) * time.Second)
	return 0
}

//export __wrap_usleep
func __wrap_usleep(us uint32) int32 {
	blobSleep(time.Duration(us) * time.Microsecond)
	return 0
}

//export vTaskDelay
func vTaskDelay(ticks uint32) {
	blobSleep(time.Duration(ticks) * 10 * time.Millisecond)
}

//export esp_wifi_connect
func esp_wifi_connect() int32 { return llgo_wifi_connect() }

//export esp_wifi_disconnect
func esp_wifi_disconnect() int32 {
	return cWiFiDisconnectInternal()
}

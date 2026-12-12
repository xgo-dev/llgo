//go:build llgo && baremetal && !llgo.idf && esp32c3flash

package radio

import (
	"time"
	"unsafe"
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
	time.Sleep(max(d, time.Millisecond))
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

var xorshiftState uint32 = 0x12345678

func mixRandom() uint32 {
	t := uint32(timeUsNow())
	xorshiftState ^= t + 0x85ebca6b + (xorshiftState << 6) + (xorshiftState >> 2)
	return xorshiftState
}

func nextRandom() uint32 {
	mixRandom()
	xorshiftState ^= xorshiftState << 13
	xorshiftState ^= xorshiftState >> 17
	xorshiftState ^= xorshiftState << 5
	return xorshiftState
}

//export esp_fill_random
func esp_fill_random(buf unsafe.Pointer, length uintptr) {
	if buf == nil || length == 0 {
		return
	}
	p := unsafe.Slice((*byte)(buf), int(length))
	i := 0
	for len(p)-i >= 4 {
		v := nextRandom()
		p[i] = byte(v)
		p[i+1] = byte(v >> 8)
		p[i+2] = byte(v >> 16)
		p[i+3] = byte(v >> 24)
		i += 4
	}
	if i < len(p) {
		v := mixRandom()
		for n := 0; i+n < len(p); n++ {
			p[i+n] = byte(v >> (8 * n))
		}
	}
}

//export esp_random
func esp_random() uint32 {
	return nextRandom()
}

//export esp_wifi_connect
func esp_wifi_connect() int32 {
	return cWiFiConnectInternal()
}

//export esp_wifi_disconnect
func esp_wifi_disconnect() int32 {
	return cWiFiDisconnectInternal()
}

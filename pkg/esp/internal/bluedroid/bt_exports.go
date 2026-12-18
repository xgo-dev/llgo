//go:build llgo && baremetal && esp32s31

package bluedroid

// BT-specific OSAL exports on top of the copied wifi core: the pieces the
// btdm_osal_llgo.c overrides need that the wifi OSI table never asked for
// (semaphore count, self-allocated timer handles, timer activity/expiry
// queries, the esp-timer wall clock aliases).

import (
	"sync"
	"time"
	"unsafe"
)

var _ = unsafe.Pointer(nil)

// llgo_osal_esp_timer_us: the OSAL's cycle-CSR microsecond clock (C side,
// shared with the wifi table's _esp_timer_get_time).
//
//go:linkname cEspTimerUs C.llgo_osal_esp_timer_get_time
func cEspTimerUs() int64

//export llgo_osal_esp_timer_us
func osalEspTimerUs() int64 { return cEspTimerUs() }

//export llgo_osal_esp_timer_ms
func osalEspTimerMs() uint32 { return uint32(cEspTimerUs() / 1000) }

// ---- semaphore count (uxSemaphoreGetCount shape) ----

//export llgo_osal_sem_count
func osalSemCount(h uintptr) int32 {
	if semByHandle(h) == nil {
		return 0
	}
	return int32(cSemCount(h))
}

// ---- self-allocated timer handles ----
//
// The wifi blob allocated its own ets_timer structs and passed their
// addresses; the BT callout wrapper asks the OSAL for a handle instead. The
// handle is a Go-owned box so the address stays stable, feeding the same
// timer registry the blob-provided handles use (timerRecord keys on the
// pointer value alone).

var (
	timerBoxMu sync.Mutex
	timerBoxes [][]byte
)

//export llgo_osal_timer_alloc
func osalTimerAlloc(owner uintptr) uintptr {
	_ = owner
	box := make([]byte, 16)
	timerBoxMu.Lock()
	timerBoxes = append(timerBoxes, box)
	timerBoxMu.Unlock()
	h := uintptr(unsafe.Pointer(&box[0]))
	timerRecord(h) // pre-register so setfn/arm/disarm see a stable entry
	return h
}

//export llgo_osal_timer_free
func osalTimerFree(h uintptr) { timerDrop(h) }

//export llgo_osal_timer_is_active
func osalTimerIsActive(h uintptr) int32 {
	timerMu.Lock()
	t := timers[h]
	armed := t != nil && t.armed && !t.dead
	timerMu.Unlock()
	if armed {
		return 1
	}
	return 0
}

//export llgo_osal_timer_expiry_ms
func osalTimerExpiryMs(h uintptr) uint32 {
	timerMu.Lock()
	t := timers[h]
	var ms uint32
	if t != nil && t.armed && !t.dead {
		remaining := t.deadline.Sub(time.Now())
		if remaining < 0 {
			remaining = 0
		}
		ms = osalEspTimerMs() + uint32(remaining/time.Millisecond)
	}
	timerMu.Unlock()
	return ms
}

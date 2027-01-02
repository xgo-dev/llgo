//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/wifievent"
)

// parseDisconnectedReason decodes the common STA_DISCONNECTED reason field
// from the blob's event payload. It replaces the per-target C adapters' nil/
// header checks with one Go contract used by all targets.
func parseDisconnectedReason(data unsafe.Pointer) uint8 {
	if data == nil {
		return 0
	}
	return wifievent.DecodeDisconnectedReason(unsafe.Slice((*byte)(data), 40))
}

// parseAPSTAEvent decodes the common AP_STACONNECTED/AP_STADISCONNECTED
// prefix into the caller's outputs. Outputs are zeroed for a nil or short
// payload, matching the C3 adapter's conservative default and the S31 path's
// zero-initialized callers.
func parseAPSTAEvent(data unsafe.Pointer, macOut *uint8, aidOut *uint16, reasonOut *int32) {
	var ev wifievent.APSTA
	if data != nil {
		if reasonOut != nil {
			ev = wifievent.DecodeAPSTA(unsafe.Slice((*byte)(data), 10), true)
		} else {
			ev = wifievent.DecodeAPSTA(unsafe.Slice((*byte)(data), 8), false)
		}
	}
	if macOut != nil {
		copy(unsafe.Slice(macOut, 6), ev.MAC[:])
	}
	if aidOut != nil {
		*aidOut = ev.AID
	}
	if reasonOut != nil {
		*reasonOut = int32(ev.Reason)
	}
}

// handleRadioEvent is the single event entry shared by the C3/S3 ISR callback
// and the S31 OSI event-post hook. The targets differ only in how the blob
// delivers an event; the link-state mirror and the ABI event ring are common.
//
// Event-post contract: C3/S3's C osi.c copies the payload into its event
// queue and schedOnce drains it from the event loop; S31's
// llgo_osal_event_post runs in blob task context (never in an ISR) and the
// eventPostHook parses/copies the fields synchronously into the shared
// onWifiEventGlue -> eventpost.Queue mailbox. The glue mailbox itself copies
// entries by value, drops on full with an overflow count, and is drained by
// llgo_wifi_poll. ISR paths stay in C rings and never call this Go function.
func handleRadioEvent(eventID int32, data unsafe.Pointer) {
	switch eventID {
	case wifiEventSTAConnected:
		netifState.SetConnected(true)
		cNetifSetConnected(1)
		notifyWiFiState()
	case wifiEventSTADisconnected, wifiEventSTAStop:
		netifState.SetConnected(false)
		cNetifSetConnected(0)
		notifyWiFiState()
	case wifiEventScanDone:
		wifiScanning.Store(0)
		notifyWiFiState()
	}
	onWifiEventGlue(eventID, data)
}

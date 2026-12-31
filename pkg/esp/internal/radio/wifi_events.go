//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import "unsafe"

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
		cNetifSetConnected(1)
	case wifiEventSTADisconnected, wifiEventSTAStop:
		cNetifSetConnected(0)
	}
	onWifiEventGlue(eventID, data)
}

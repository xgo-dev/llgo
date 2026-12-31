//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import "unsafe"

// handleRadioEvent is the single event entry shared by the C3/S3 ISR callback
// and the S31 OSI event-post hook. The targets differ only in how the blob
// delivers an event; the link-state mirror and the ABI event ring are common.
func handleRadioEvent(eventID int32, data unsafe.Pointer) {
	switch eventID {
	case wifiEventSTAConnected:
		cNetifSetConnected(1)
	case wifiEventSTADisconnected, wifiEventSTAStop:
		cNetifSetConnected(0)
	}
	onWifiEventGlue(eventID, data)
}

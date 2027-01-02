//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

// Hosted builds and baremetal targets without the DWC2 USB OTG controller:
// Open reports ErrNotSupported. The rest of the package (descriptor parsers,
// HID report decoding, the DWC2 core driven by a fake register window) is
// ordinary Go and stays testable on the host.
package usbhost

var openController = func() (*controller, error) {
	initSentinels()
	return nil, ErrNotSupported
}

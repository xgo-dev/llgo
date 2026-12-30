//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): the C glue only exists in the
// ESP-IDF link environment, so every binding is a package-level function
// value whose default returns errUnsupported. Host tests replace the values
// to drive the wrapper paths. It lies between the real esp_err ranges so it
// can never be mistaken for one.
package i2s

const errUnsupported = 0x7F00

var newChannel = func(handle *uintptr, tx int32, slave int32) int32 {
	_, _, _ = handle, tx, slave
	return errUnsupported
}
var initStd = func(chan_ uintptr, mclk int32, bclk int32, ws int32, dout int32,
	din int32, bits int32, slotMode int32, sampleRateHz int32) int32 {
	_, _, _, _, _, _, _, _, _ = chan_, mclk, bclk, ws, dout, din, bits, slotMode, sampleRateHz
	return errUnsupported
}
var txRing = func(chan_ uintptr) (int32, int32, int32) { _ = chan_; return -1, -1, -1 }
var enable = func(chan_ uintptr) int32 { _ = chan_; return errUnsupported }
var disable = func(chan_ uintptr) int32 { _ = chan_; return errUnsupported }
var write = func(chan_ uintptr, data *uint8, length int32, written *int32, timeoutMs int32) int32 {
	_, _, _, _, _ = chan_, data, length, written, timeoutMs
	return errUnsupported
}
var read = func(chan_ uintptr, data *uint8, length int32, filled *int32, timeoutMs int32) int32 {
	_, _, _, _, _ = chan_, data, length, filled, timeoutMs
	return errUnsupported
}
var del = func(chan_ uintptr) int32 { _ = chan_; return errUnsupported }

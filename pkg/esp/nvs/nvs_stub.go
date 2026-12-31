//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): the bare-metal flash driver only
// exists on supported ESP32 targets, so every binding is a package-level
// function value whose default returns errUnsupported. Host tests replace
// the values to drive the wrapper paths. It lies between the real esp_err
// ranges so it can never be mistaken for one.
package nvs

const errUnsupported = 0x7F00

var flashInit = func() int32 { return errUnsupported }
var flashDeinit = func() int32 { return errUnsupported }

var openNs = func(ns *byte, nsLen int32, handle *uintptr) int32 {
	_, _, _ = ns, nsLen, handle
	return errUnsupported
}
var closeNs = func(handle uintptr) { _ = handle }

var getU8 = func(h uintptr, key *byte, keyLen int32, out *uint8) int32 {
	_, _, _, _ = h, key, keyLen, out
	return errUnsupported
}
var getI32 = func(h uintptr, key *byte, keyLen int32, out *int32) int32 {
	_, _, _, _ = h, key, keyLen, out
	return errUnsupported
}
var getU64 = func(h uintptr, key *byte, keyLen int32, out *uint64) int32 {
	_, _, _, _ = h, key, keyLen, out
	return errUnsupported
}
var getStr = func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
	_, _, _, _, _ = h, key, keyLen, outLen, outBuf
	return errUnsupported
}
var getBlob = func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
	_, _, _, _, _ = h, key, keyLen, outLen, outBuf
	return errUnsupported
}
var setU8 = func(h uintptr, key *byte, keyLen int32, v uint8) int32 {
	_, _, _, _ = h, key, keyLen, v
	return errUnsupported
}
var setI32 = func(h uintptr, key *byte, keyLen int32, v int32) int32 {
	_, _, _, _ = h, key, keyLen, v
	return errUnsupported
}
var setU64 = func(h uintptr, key *byte, keyLen int32, v uint64) int32 {
	_, _, _, _ = h, key, keyLen, v
	return errUnsupported
}
var setStr = func(h uintptr, key *byte, keyLen int32, val *byte) int32 {
	_, _, _, _ = h, key, keyLen, val
	return errUnsupported
}
var setBlob = func(h uintptr, key *byte, keyLen int32, val *byte, valLen int32) int32 {
	_, _, _, _, _ = h, key, keyLen, val, valLen
	return errUnsupported
}
var eraseKey = func(h uintptr, key *byte, keyLen int32) int32 {
	_, _, _ = h, key, keyLen
	return errUnsupported
}
var commit = func(h uintptr) int32 { _ = h; return errUnsupported }

var listKeys = func(ns *byte, nsLen int32, outCount *int32, outTable **byte) int32 {
	_, _, _, _ = ns, nsLen, outCount, outTable
	return errUnsupported
}
var getStats = func(used *int32, free *int32, available *int32, total *int32, nsCount *int32) int32 {
	_, _, _, _, _ = used, free, available, total, nsCount
	return errUnsupported
}

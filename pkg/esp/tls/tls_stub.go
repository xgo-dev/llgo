//go:build !(llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): the bare-metal mbedTLS stack only
// links on the ESP32-C3 flash and S31 targets for now, so every binding is a package-level
// function value whose default returns errUnsupported and nowMs returns 0.
// Host tests replace the values to drive the real dial/session state machines.
package tls

// errUnsupported is what every stub below returns: it lies outside the TLS
// code segment (0x7E00), the lwip errno range and the DNS h_errno range, so
// it can never be mistaken for a real code. (The net package's stubs use
// the same value; the packages are independent, the number is simply a
// shared convention for "no device here".)
const errUnsupported = 0x7F00

var tlsNew = func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
	verifyNone int32, minVersion int32, h *uintptr) int32 {
	_, _, _, _, _, _, _, _ = fd, caPEM, caLen, host, hostLen, verifyNone, minVersion, h
	return errUnsupported
}

var tlsVersion = func(h uintptr) *byte { _ = h; return nil }

var tlsCiphersuite = func(h uintptr) *byte { _ = h; return nil }

var tlsPeerCert = func(h uintptr, buf *byte, cap int32, outLen *int32) int32 {
	_, _, _, _ = h, buf, cap, outLen
	return errUnsupported
}

var tlsHandstep = func(h uintptr) int32 { _ = h; return errUnsupported }

var tlsRead = func(h uintptr, buf *byte, length int32, n *int32) int32 {
	_, _, _, _ = h, buf, length, n
	return errUnsupported
}

var tlsWrite = func(h uintptr, buf *byte, length int32, n *int32) int32 {
	_, _, _, _ = h, buf, length, n
	return errUnsupported
}

var tlsBytesAvail = func(h uintptr) int32 { _ = h; return 0 }

var tlsCloseNotify = func(h uintptr) int32 { _ = h; return errUnsupported }

var tlsFree = func(h uintptr) { _ = h }

var netSocket = func(fd *int32) int32 { _ = fd; return errUnsupported }

var netConnect = func(fd int32, ip uint32, port int32) int32 {
	_, _, _ = fd, ip, port
	return errUnsupported
}

var netResolve = func(host *byte, length int32, ip *uint32) int32 {
	_, _, _ = host, length, ip
	return errUnsupported
}

var netPoll = func(fd int32, wantWrite int32, timeoutMs int32, ready *int32) int32 {
	_, _, _, _ = fd, wantWrite, timeoutMs, ready
	*ready = 0
	return errUnsupported
}

var netSockError = func(fd int32, err *int32) int32 {
	_, _ = fd, err
	return errUnsupported
}

var netShutdown = func(fd int32, how int32) int32 {
	_, _ = fd, how
	return errUnsupported
}

var netClose = func(fd int32) int32 { _ = fd; return errUnsupported }

var nowMs = func() uint32 { return 0 }

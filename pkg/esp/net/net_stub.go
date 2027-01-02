//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s31 && !esp32s3)

// Host build (go build / go vet / gopls): the C glue only exists in the
// ESP-IDF link environment, so every binding is a package-level function
// value whose default returns errUnsupported and nowMs returns 0. Host
// tests replace the values to drive the real state machines against a fake
// driver.
package net

// errUnsupported is what every stub below returns: it lies outside both the
// lwip errno range and the DNS h_errno range so it can never be mistaken
// for a real code.
const errUnsupported = 0x7F00

var netSocket = func(fd *int32) int32 { _ = fd; return errUnsupported }

var netConnect = func(fd int32, ip uint32, port int32) int32 {
	_, _, _ = fd, ip, port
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

var netRecv = func(fd int32, buf *uint8, length int32, n *int32) int32 {
	_, _, _, _ = fd, buf, length, n
	return errUnsupported
}

var netSend = func(fd int32, buf *uint8, length int32, n *int32) int32 {
	_, _, _, _ = fd, buf, length, n
	return errUnsupported
}

var netShutdown = func(fd int32, how int32) int32 {
	_, _ = fd, how
	return errUnsupported
}

var netClose = func(fd int32) int32 { _ = fd; return errUnsupported }

var netBindListen = func(fd int32, port int32, backlog int32) int32 {
	_, _, _ = fd, port, backlog
	return errUnsupported
}

var netDgramSocket = func(fd *int32) int32 { _ = fd; return errUnsupported }

var netBind = func(fd int32, ip uint32, port int32) int32 {
	_, _, _ = fd, ip, port
	return errUnsupported
}

var netSendTo = func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
	_, _, _, _, _, _ = fd, buf, length, ip, port, n
	return errUnsupported
}

var netRecvFrom = func(fd int32, buf *uint8, length int32, ip *uint32, port *int32, n *int32) int32 {
	_, _, _, _, _, _ = fd, buf, length, ip, port, n
	return errUnsupported
}

var netAccept = func(fd int32, connFd *int32) int32 {
	_, _ = fd, connFd
	return errUnsupported
}

var netResolve = func(host *uint8, hostLen int32, ip *uint32) int32 {
	_, _, _ = host, hostLen, ip
	return errUnsupported
}

var nowMs = func() uint32 { return 0 }

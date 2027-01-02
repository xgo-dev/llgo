//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s31 && !esp32s3)

package net

import "testing"

func TestHostStubDefaults(t *testing.T) {
	fd := int32(0)
	var ip uint32
	var port, n, ready int32
	var buf uint8
	var host uint8
	if netSocket(&fd) != errUnsupported || netConnect(0, 0, 0) != errUnsupported ||
		netPoll(0, 0, 0, &ready) != errUnsupported || ready != 0 ||
		netSockError(0, &n) != errUnsupported ||
		netRecv(0, &buf, 1, &n) != errUnsupported ||
		netSend(0, &buf, 1, &n) != errUnsupported ||
		netShutdown(0, 0) != errUnsupported || netClose(0) != errUnsupported ||
		netBindListen(0, 0, 0) != errUnsupported ||
		netDgramSocket(&fd) != errUnsupported ||
		netBind(0, 0, 0) != errUnsupported ||
		netSendTo(0, &buf, 1, 0, 0, &n) != errUnsupported ||
		netRecvFrom(0, &buf, 1, &ip, &port, &n) != errUnsupported ||
		netAccept(0, &fd) != errUnsupported ||
		netResolve(&host, 0, &ip) != errUnsupported ||
		nowMs() != 0 {
		t.Fatal("host stub default behavior changed")
	}
}

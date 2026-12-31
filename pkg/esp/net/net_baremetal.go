//go:build llgo && baremetal

// Bare-metal build: the same bodyless llgo_net_* externs the llgo.idf
// build binds (net_idf.go), resolved by whatever C glue the bare-metal
// link carries - for the esp32s31-flash demos that is the lwIP-backed
// glue in _demo/esp-net-raw/lwipport. The llgo.idf tag itself cannot be
// used here: it is the IDF-integration switch (it also selects the IDF
// variants of runtime/time - finalizer -> libffi, vTaskDelay, heap_caps),
// so a bare-metal target declares this file instead of passing the tag.
//
// Signatures follow the pkg/esp/README.md boundary rule: integer and
// pointer only, every value producer takes an out-pointer so errors
// travel as returned lwip errno values.
package net

import _ "unsafe" // for go:linkname

//go:linkname netSocket C.llgo_net_socket
func netSocket(fd *int32) int32

//go:linkname netConnect C.llgo_net_connect
func netConnect(fd int32, ip uint32, port int32) int32

//go:linkname netPoll C.llgo_net_poll
func netPoll(fd int32, wantWrite int32, timeoutMs int32, ready *int32) int32

//go:linkname netSockError C.llgo_net_sock_error
func netSockError(fd int32, err *int32) int32

//go:linkname netRecv C.llgo_net_recv
func netRecv(fd int32, buf *uint8, length int32, n *int32) int32

//go:linkname netSend C.llgo_net_send
func netSend(fd int32, buf *uint8, length int32, n *int32) int32

//go:linkname netShutdown C.llgo_net_shutdown
func netShutdown(fd int32, how int32) int32

//go:linkname netClose C.llgo_net_close
func netClose(fd int32) int32

//go:linkname tcpSnapC C.llgo_net_tcpsnap
func tcpSnapC(out *uint32, max uint32) uint32

// TCPSnap fills out with one 7-word record per active TCP PCB and returns
// the word count.
func TCPSnap(out []uint32) int {
	if len(out) == 0 {
		return 0
	}
	return int(tcpSnapC(&out[0], uint32(len(out))))
}

//go:linkname netBindListen C.llgo_net_bind_listen
func netBindListen(fd int32, port int32, backlog int32) int32

//go:linkname netDgramSocket C.llgo_net_dgram_socket
func netDgramSocket(fd *int32) int32

//go:linkname netBind C.llgo_net_bind
func netBind(fd int32, ip uint32, port int32) int32

//go:linkname netSendTo C.llgo_net_sendto
func netSendTo(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32

//go:linkname netRecvFrom C.llgo_net_recvfrom
func netRecvFrom(fd int32, buf *uint8, length int32, ip *uint32, port *int32, n *int32) int32

//go:linkname netAccept C.llgo_net_accept
func netAccept(fd int32, connFd *int32) int32

//go:linkname netResolve C.llgo_net_resolve
func netResolve(host *uint8, hostLen int32, ip *uint32) int32

//go:linkname nowMs C.llgo_net_now_ms
func nowMs() uint32

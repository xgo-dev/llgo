// Bodyless linkname externs for the bare-metal link - the same llgo_net_* C
// ABI pkg/esp/net's net_idf.go binds under the llgo.idf tag. The tag is an
// IDF-integration switch that also flips runtime/time to their IDF variants
// (finalizer -> libffi, vTaskDelay, heap_caps), so a bare-metal esp32s31
// build cannot pass it globally; this demo's copy of the two API files
// (byte-identical to pkg/esp/net) binds the ABI here instead. The lwipport
// package's net_glue.c provides the definitions; the Go API files carry no
// change beyond the package name.
package netapi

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

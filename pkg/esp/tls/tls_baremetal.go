//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

package tls

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mbedtls"
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wallclock"
)

const (
	LLGoPackage = "link"
	LLGoFiles   = "-Os -I${LLGO_PKG_DIR}/../internal/mbedtls/_include " +
		"-DMBEDTLS_CONFIG_FILE=\"mbedtls_config_llgo.h\" " +
		"-DTF_PSA_CRYPTO_CONFIG_FILE=\"crypto_config_llgo.h\": " +
		"_wrap/tls_baremetal.c"
)

var _ = mbedtls.EnsureLinked

//go:linkname llgoEntropyFill runtime.llgoEntropyFill
func llgoEntropyFill(b []byte) bool

//export llgo_tls_hw_random
func llgoTLSHwRandom(buf *byte, length uint32) int32 {
	if buf == nil || length == 0 {
		return 1
	}
	if llgoEntropyFill(unsafe.Slice(buf, int(length))) {
		return 1
	}
	return 0
}

// llgoTLSWallTime reports the wall clock in Unix seconds for the mbedtls
// glue's time and verify callbacks, or -1 while the clock is unanchored
// (pkg/esp/wallclock.Set / sntp.Sync has not run). The glue turns -1 into a
// fixed epoch for date arithmetic and clears the expired/future verification
// flags, preserving date-unchecked TLS until the wall clock is trustworthy.
//
//export llgo_tls_wall_time
func llgoTLSWallTime() int64 {
	sec, ok := wallclock.Now()
	if !ok {
		return -1
	}
	return sec
}

//go:linkname tlsNew C.llgo_tls_new
func tlsNew(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
	verifyNone int32, minVersion int32, h *uintptr) int32

//go:linkname tlsVersion C.llgo_tls_version
func tlsVersion(h uintptr) *byte

//go:linkname tlsCiphersuite C.llgo_tls_ciphersuite
func tlsCiphersuite(h uintptr) *byte

//go:linkname tlsPeerCert C.llgo_tls_peer_cert
func tlsPeerCert(h uintptr, buf *byte, cap int32, outLen *int32) int32

//go:linkname tlsHandstep C.llgo_tls_handstep
func tlsHandstep(h uintptr) int32

//go:linkname tlsRead C.llgo_tls_read
func tlsRead(h uintptr, buf *byte, length int32, n *int32) int32

//go:linkname tlsWrite C.llgo_tls_write
func tlsWrite(h uintptr, buf *byte, length int32, n *int32) int32

//go:linkname tlsBytesAvail C.llgo_tls_bytes_avail
func tlsBytesAvail(h uintptr) int32

//go:linkname tlsCloseNotify C.llgo_tls_close_notify
func tlsCloseNotify(h uintptr) int32

//go:linkname tlsFree C.llgo_tls_free
func tlsFree(h uintptr)

//go:linkname netSocket C.llgo_net_socket
func netSocket(fd *int32) int32

//go:linkname netConnect C.llgo_net_connect
func netConnect(fd int32, ip uint32, port int32) int32

//go:linkname netResolve C.llgo_net_resolve
func netResolve(host *byte, length int32, ip *uint32) int32

//go:linkname netPoll C.llgo_net_poll
func netPoll(fd int32, wantWrite int32, timeoutMs int32, ready *int32) int32

//go:linkname netSockError C.llgo_net_sock_error
func netSockError(fd int32, err *int32) int32

//go:linkname netShutdown C.llgo_net_shutdown
func netShutdown(fd int32, how int32) int32

//go:linkname netClose C.llgo_net_close
func netClose(fd int32) int32

//go:linkname nowMs C.llgo_net_now_ms
func nowMs() uint32

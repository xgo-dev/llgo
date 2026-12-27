//go:build windows

package multicore

import (
	"errors"
	"syscall"
)

const (
	wsaENotConn  syscall.Errno = 10057
	wsaEShutdown syscall.Errno = 10058
)

func isExpectedPeerCloseErr(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) ||
		errors.Is(err, syscall.WSAECONNABORTED) ||
		errors.Is(err, syscall.ERROR_NETNAME_DELETED) ||
		errors.Is(err, syscall.ERROR_BROKEN_PIPE) ||
		errors.Is(err, syscall.ERROR_OPERATION_ABORTED) ||
		errors.Is(err, wsaENotConn) ||
		errors.Is(err, wsaEShutdown)
}

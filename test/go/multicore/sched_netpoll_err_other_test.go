//go:build !unix && !windows

package multicore

func isExpectedPeerCloseErr(err error) bool {
	_ = err
	return false
}

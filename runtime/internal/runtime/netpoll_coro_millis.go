//go:build llgo && coro && !baremetal && (linux || windows)

package runtime

// Round up a partial millisecond. Both epoll and IOCP use -1 for infinity.
func pollMillis(delay int64) int32 {
	if delay <= 0 {
		return int32(delay)
	}
	const maxMS = 1<<31 - 1
	if delay > maxMS*1e6 {
		return maxMS
	}
	return int32((delay + 1e6 - 1) / 1e6)
}

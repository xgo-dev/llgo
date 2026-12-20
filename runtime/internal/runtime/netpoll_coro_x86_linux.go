//go:build llgo && coro && !baremetal && (amd64 || 386)

package runtime

// epoll_event.data starts at byte 4 on x86 Linux. Two words keep
// the registration key independent of Go's uint64 alignment.
type pollEvent struct {
	events uint32
	key    [2]uint32
}

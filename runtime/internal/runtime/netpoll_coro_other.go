//go:build llgo && coro && !wasm && !baremetal && !darwin && !linux && !windows

package runtime

// Without an integrated network poller, an idle M waits on its own condition
// variable. For example, on FreeBSD only the run queues supply work here.
func checkTimers()            {}
func netpollNeeded() bool     { return false }
func netpollRunnable() *g     { return nil }
func netpollWait(*coroM) bool { return false }
func netpollWakeM(*coroM)     {}

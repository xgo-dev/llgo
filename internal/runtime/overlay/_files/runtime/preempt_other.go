//go:build llgo && !darwin && !linux && !(embedded && sched_none)

package runtime

//go:nosplit
func rtSysmonSupported() bool { return false }

//go:nosplit
func rtSysmonFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	_, _, _ = addr, val, timeoutNs
}

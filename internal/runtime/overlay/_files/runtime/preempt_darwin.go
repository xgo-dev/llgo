//go:build llgo && darwin && !(embedded && sched_none)

package runtime

//go:nosplit
func rtSysmonSupported() bool { return true }

//go:nosplit
func rtSysmonFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	// Darwin osFutexWait uses __ulock_wait with an integer microsecond timeout
	// and never touches TLS or darwinBootTS.
	osFutexWait(addr, val, timeoutNs)
}

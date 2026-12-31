//go:build llgo && llgo_dsim && windows && !embedded && !wasm

package runtime

import "unsafe"

// Raw Windows SRW-condvar futex wait/wake used internally by the deterministic
// simulator token controller without recursing through intercepted osFutexWait/Wake.

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	if addr == nil || timeoutNs == 0 {
		return
	}
	if rtAtomicLoadSeq32(addr) != val {
		return
	}
	ms := winTimeoutMs(timeoutNs)
	b := winFutexBucketFor(addr)
	a := uintptr(unsafe.Pointer(addr))
	winAcquireSRWLockExclusive(&b.srw)
	if rtAtomicLoadSeq32(addr) == val {
		if b.waiters == 0 {
			b.addr = a
			b.distinct = 0
		} else if b.addr != a {
			b.distinct = 1
		}
		b.waiters++
		savedErr := winGetLastError()
		winSleepConditionVariableSRW(&b.cv, &b.srw, ms, 0)
		winSetLastError(savedErr)
		b.waiters--
		if b.waiters == 0 {
			b.addr = 0
			b.distinct = 0
		}
	}
	winReleaseSRWLockExclusive(&b.srw)
}

//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWake(addr *uint32, count int32) {
	if addr == nil || count <= 0 {
		return
	}
	b := winFutexBucketFor(addr)
	a := uintptr(unsafe.Pointer(addr))
	winAcquireSRWLockExclusive(&b.srw)
	n := b.waiters
	multi := b.distinct != 0
	same := b.addr == a
	if n > 0 && (multi || same) {
		if count == 1 && !multi {
			winWakeConditionVariable(&b.cv)
		} else {
			winWakeAllConditionVariable(&b.cv)
		}
	}
	winReleaseSRWLockExclusive(&b.srw)
}

package directive

import "testing"

func TestBlockingOrReentrantCDenyList(t *testing.T) {
	mustBlock := []string{
		"read", "write", "pread", "pwrite",
		"recv", "recvfrom", "recvmsg", "send", "sendto", "sendmsg",
		"accept", "accept4", "connect",
		"poll", "ppoll", "select", "pselect", "select$1050",
		"kevent", "kevent64", "epoll_wait", "epoll_pwait",
		"futex", "sleep", "usleep", "nanosleep", "nanosleep$UNIX2003", "clock_nanosleep",
		"wait", "waitpid", "wait4",
		"pthread_create", "pthread_mutex_lock", "pthread_cond_wait", "pthread_cond_timedwait", "pthread_join",
		"qsort", "qsort_r", "bsearch", "signal", "sigaction", "system", "popen",
		"WaitForSingleObject", "WaitForSingleObjectEx",
		"WaitForMultipleObjects", "WaitForMultipleObjectsEx",
		"Sleep", "SleepEx",
		"GetQueuedCompletionStatus", "GetQueuedCompletionStatusEx",
		"SleepConditionVariableSRW", "SleepConditionVariableCS",
		"AcquireSRWLockExclusive", "EnterCriticalSection",
		"EnumWindows", "SetConsoleCtrlHandler",
	}
	for _, sym := range mustBlock {
		if !IsKnownBlockingOrReentrantC(sym) {
			t.Errorf("IsKnownBlockingOrReentrantC(%q) = false, want true", sym)
		}
	}

	mustNotBlock := []string{
		"", "sin", "cos", "sqrt", "abs", "strlen", "memcpy", "memmove", "malloc", "free",
		"getpid", "pthread_self", "clock_gettime", "GetCurrentThreadId", "GetLastError",
	}
	for _, sym := range mustNotBlock {
		if IsKnownBlockingOrReentrantC(sym) {
			t.Errorf("IsKnownBlockingOrReentrantC(%q) = true, want false", sym)
		}
	}

	// Ensure allowlistedNonBlockingC and blockingOrReentrantC are strictly disjoint.
	for sym := range allowlistedNonBlockingC {
		if IsKnownBlockingOrReentrantC(sym) {
			t.Errorf("symbol %q appears in both allowlistedNonBlockingC and blockingOrReentrantC", sym)
		}
		if IsNoCFenceC(sym) {
			t.Errorf("symbol %q appears in both allowlistedNonBlockingC and noCFenceC", sym)
		}
	}
}

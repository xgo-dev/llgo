package directive

import "strings"

// allowlistedNonBlockingC lists C standard library functions assumed to invoke
// no Go callbacks and perform no non-local jumps (setjmp/longjmp), so calls are
// eligible for the zero-CFence fast path. Note that allocators and string/math
// helpers here are not strictly leaf functions in libc; the safety criterion is
// absence of Go re-entry and non-local control transfer.
var allowlistedNonBlockingC = map[string]struct{}{
	// <math.h> (double, float, long double variants)
	"acos": {}, "acosf": {}, "acosl": {},
	"acosh": {}, "acoshf": {}, "acoshl": {},
	"asin": {}, "asinf": {}, "asinl": {},
	"asinh": {}, "asinhf": {}, "asinhl": {},
	"atan": {}, "atanf": {}, "atanl": {},
	"atan2": {}, "atan2f": {}, "atan2l": {},
	"atanh": {}, "atanhf": {}, "atanhl": {},
	"cbrt": {}, "cbrtf": {}, "cbrtl": {},
	"ceil": {}, "ceilf": {}, "ceill": {},
	"copysign": {}, "copysignf": {}, "copysignl": {},
	"cos": {}, "cosf": {}, "cosl": {},
	"cosh": {}, "coshf": {}, "coshl": {},
	"erf": {}, "erff": {}, "erfl": {},
	"erfc": {}, "erfcf": {}, "erfcl": {},
	"exp": {}, "expf": {}, "expl": {},
	"exp2": {}, "exp2f": {}, "exp2l": {},
	"expm1": {}, "expm1f": {}, "expm1l": {},
	"fabs": {}, "fabsf": {}, "fabsl": {},
	"fdim": {}, "fdimf": {}, "fdiml": {},
	"floor": {}, "floorf": {}, "floorl": {},
	"fma": {}, "fmaf": {}, "fmal": {},
	"fmax": {}, "fmaxf": {}, "fmaxl": {},
	"fmin": {}, "fminf": {}, "fminl": {},
	"fmod": {}, "fmodf": {}, "fmodl": {},
	"frexp": {}, "frexpf": {}, "frexpl": {},
	"hypot": {}, "hypotf": {}, "hypotl": {},
	"ilogb": {}, "ilogbf": {}, "ilogbl": {},
	"j0": {}, "j1": {}, "jn": {},
	"ldexp": {}, "ldexpf": {}, "ldexpl": {},
	"lgamma": {}, "lgammaf": {}, "lgammal": {},
	"llrint": {}, "llrintf": {}, "llrintl": {},
	"llround": {}, "llroundf": {}, "llroundl": {},
	"log": {}, "logf": {}, "logl": {},
	"log10": {}, "log10f": {}, "log10l": {},
	"log1p": {}, "log1pf": {}, "log1pl": {},
	"log2": {}, "log2f": {}, "log2l": {},
	"logb": {}, "logbf": {}, "logbl": {},
	"lrint": {}, "lrintf": {}, "lrintl": {},
	"lround": {}, "lroundf": {}, "lroundl": {},
	"modf": {}, "modff": {}, "modfl": {},
	"nan": {}, "nanf": {}, "nanl": {},
	"nearbyint": {}, "nearbyintf": {}, "nearbyintl": {},
	"nextafter": {}, "nextafterf": {}, "nextafterl": {},
	"pow": {}, "powf": {}, "powl": {},
	"remainder": {}, "remainderf": {}, "remainderl": {},
	"remquo": {}, "remquof": {}, "remquol": {},
	"rint": {}, "rintf": {}, "rintl": {},
	"round": {}, "roundf": {}, "roundl": {},
	"scalbln": {}, "scalblnf": {}, "scalblnl": {},
	"scalbn": {}, "scalbnf": {}, "scalbnl": {},
	"sin": {}, "sinf": {}, "sinl": {},
	"sinh": {}, "sinhf": {}, "sinhl": {},
	"sqrt": {}, "sqrtf": {}, "sqrtl": {},
	"tan": {}, "tanf": {}, "tanl": {},
	"tanh": {}, "tanhf": {}, "tanhl": {},
	"tgamma": {}, "tgammaf": {}, "tgammal": {},
	"trunc": {}, "truncf": {}, "truncl": {},
	"y0": {}, "y1": {}, "yn": {},

	// <stdlib.h> integer math, string-to-number conversions, and heap allocators
	"abs": {}, "labs": {}, "llabs": {},
	"div": {}, "ldiv": {}, "lldiv": {},
	"atoi": {}, "atol": {}, "atoll": {}, "atof": {},
	"strtol": {}, "strtoll": {}, "strtoul": {}, "strtoull": {},
	"strtof": {}, "strtod": {}, "strtold": {},
	"malloc": {}, "calloc": {}, "realloc": {}, "free": {},
	"aligned_alloc": {}, "posix_memalign": {},

	// <string.h> / <strings.h> memory and string operations
	"memcpy": {}, "memmove": {}, "memset": {}, "memcmp": {},
	"memchr": {}, "memrchr": {},
	"strlen": {}, "strnlen": {},
	"strcmp": {}, "strncmp": {}, "strcasecmp": {}, "strncasecmp": {},
	"strcpy": {}, "strncpy": {}, "strcat": {}, "strncat": {},
	"stpcpy": {}, "stpncpy": {}, "strlcpy": {}, "strlcat": {},
	"strchr": {}, "strrchr": {}, "strstr": {}, "strpbrk": {},
	"strspn": {}, "strcspn": {},
	"strdup": {}, "strndup": {},
	"bcmp": {}, "bcopy": {}, "bzero": {},
	"ffs": {}, "ffsl": {}, "ffsll": {},

	// <ctype.h> character classification and case conversion
	"isalnum": {}, "isalpha": {}, "isascii": {}, "isblank": {},
	"iscntrl": {}, "isdigit": {}, "isgraph": {}, "islower": {},
	"isprint": {}, "ispunct": {}, "isspace": {}, "isupper": {},
	"isxdigit": {}, "tolower": {}, "toupper": {},
}

// noCFenceC lists returns_twice and non-local-jump C functions that MUST NEVER
// be wrapped in a cold $cfence helper frame.
var noCFenceC = map[string]struct{}{
	"setjmp":            {},
	"_setjmp":           {},
	"__setjmp":          {},
	"sigsetjmp":         {},
	"__sigsetjmp":       {},
	"_setjmpex":         {},
	"__builtin_setjmp":  {},
	"longjmp":           {},
	"_longjmp":          {},
	"__longjmp":         {},
	"siglongjmp":        {},
	"__siglongjmp":      {},
	"__builtin_longjmp": {},
	"vfork":             {},
	"__vfork":           {},
	"getcontext":        {},
	"setcontext":        {},
	"swapcontext":       {},
	"makecontext":       {},
	"savectx":           {},
	"qsetjmp":           {},
	"llgo_setjmp":       {},
	"llgo_longjmp":      {},
}

// blockingOrReentrantC lists known blocking, waiting, lock-acquiring, or
// callback-reentrant OS/libc/Win32 APIs that MUST NOT carry //llgo:nonblocking
// outside explicitly audited package runtime OS substrate primitives.
var blockingOrReentrantC = map[string]struct{}{
	// POSIX / Linux / macOS blocking I/O and network operations
	"read": {}, "write": {}, "pread": {}, "pwrite": {},
	"readv": {}, "writev": {}, "preadv": {}, "pwritev": {},
	"recv": {}, "recvfrom": {}, "recvmsg": {}, "recvmmsg": {},
	"send": {}, "sendto": {}, "sendmsg": {}, "sendmmsg": {},
	"accept": {}, "accept4": {}, "connect": {},
	"poll": {}, "ppoll": {}, "select": {}, "pselect": {},
	"kevent": {}, "kevent64": {},
	"epoll_wait": {}, "epoll_pwait": {}, "epoll_pwait2": {},
	"io_uring_enter": {},
	"msgrcv":         {}, "msgsnd": {}, "semop": {}, "semtimedop": {},
	"flock": {}, "lockf": {}, "fsync": {}, "fdatasync": {}, "sync": {},

	// Sleep, wait, futex, signal-wait, and subprocess operations
	"futex": {},
	"sleep": {}, "usleep": {}, "nanosleep": {}, "clock_nanosleep": {},
	"pause": {}, "sigsuspend": {},
	"sigwait": {}, "sigwaitinfo": {}, "sigtimedwait": {},
	"wait": {}, "waitpid": {}, "waitid": {}, "wait3": {}, "wait4": {},
	"system": {}, "popen": {}, "pclose": {},

	// POSIX / C11 threads, mutexes, condition variables, and semaphores
	"pthread_create": {}, "pthread_join": {},
	"pthread_mutex_lock": {}, "pthread_mutex_timedlock": {},
	"pthread_rwlock_rdlock": {}, "pthread_rwlock_wrlock": {},
	"pthread_rwlock_timedrdlock": {}, "pthread_rwlock_timedwrlock": {},
	"pthread_cond_wait": {}, "pthread_cond_timedwait": {},
	"pthread_barrier_wait": {},
	"sem_wait":             {}, "sem_timedwait": {}, "sem_clockwait": {},
	"mtx_lock": {}, "mtx_timedlock": {},
	"cnd_wait": {}, "cnd_timedwait": {},
	"thrd_join": {}, "thrd_sleep": {},

	// Callback-reentrant C/POSIX library APIs
	"qsort": {}, "qsort_r": {}, "qsort_s": {},
	"bsearch": {}, "bsearch_s": {},
	"heapsort": {}, "mergesort": {},
	"twalk": {}, "tsearch": {}, "tfind": {}, "tdelete": {},
	"lsearch": {}, "lfind": {},
	"ftw": {}, "nftw": {}, "scandir": {}, "glob": {},
	"signal": {}, "sigaction": {},
	"atexit": {}, "on_exit": {}, "at_quick_exit": {},
	"dl_iterate_phdr": {}, "pthread_once": {}, "call_once": {},
	"pthread_atfork": {},

	// Windows blocking, synchronization, I/O, and callback Win32 APIs
	"WaitForSingleObject":         {},
	"WaitForSingleObjectEx":       {},
	"WaitForMultipleObjects":      {},
	"WaitForMultipleObjectsEx":    {},
	"SignalObjectAndWait":         {},
	"MsgWaitForMultipleObjects":   {},
	"MsgWaitForMultipleObjectsEx": {},
	"Sleep":                       {},
	"SleepEx":                     {},
	"GetQueuedCompletionStatus":   {},
	"GetQueuedCompletionStatusEx": {},
	"SleepConditionVariableSRW":   {},
	"SleepConditionVariableCS":    {},
	"AcquireSRWLockExclusive":     {},
	"AcquireSRWLockShared":        {},
	"EnterCriticalSection":        {},
	"WaitOnAddress":               {},
	"ConnectNamedPipe":            {},
	"ReadFile":                    {},
	"ReadFileEx":                  {},
	"WriteFile":                   {},
	"WriteFileEx":                 {},
	"EnumWindows":                 {},
	"EnumChildWindows":            {},
	"EnumThreadWindows":           {},
	"EnumDesktopWindows":          {},
	"EnumDisplayMonitors":         {},
	"SetConsoleCtrlHandler":       {},
	"CreateThread":                {},
	"CreateRemoteThread":          {},
	"QueueUserAPC":                {},
}

func isKnownBlockingOrReentrantC(sym string) bool {
	if sym == "" {
		return false
	}
	if _, ok := blockingOrReentrantC[sym]; ok {
		return true
	}
	if idx := strings.IndexByte(sym, '$'); idx > 0 {
		_, ok := blockingOrReentrantC[sym[:idx]]
		return ok
	}
	return false
}

//go:build llgo && linux && amd64

package runtime

const (
	sysNrWrite            uintptr = 1
	sysNrMmap             uintptr = 9
	sysNrMunmap           uintptr = 11
	sysNrSchedYield       uintptr = 24
	sysNrNanosleep        uintptr = 35
	sysNrFcntl            uintptr = 72
	sysNrSchedGetaffinity uintptr = 204
	sysNrClockGettime     uintptr = 228
	sysNrExitGroup        uintptr = 231
	sysNrGetrandom        uintptr = 318
)

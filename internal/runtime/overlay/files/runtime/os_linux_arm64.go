//go:build llgo && linux && arm64

package runtime

const (
	sysNrFcntl            uintptr = 25
	sysNrWrite            uintptr = 64
	sysNrExitGroup        uintptr = 94
	sysNrNanosleep        uintptr = 101
	sysNrClockGettime     uintptr = 113
	sysNrSchedGetaffinity uintptr = 123
	sysNrSchedYield       uintptr = 124
	sysNrMunmap           uintptr = 215
	sysNrMmap             uintptr = 222
	sysNrGetrandom        uintptr = 278
)

//go:build llgo && linux && arm

package runtime

const (
	sysNrWrite            uintptr = 4
	sysNrFcntl            uintptr = 55
	sysNrMunmap           uintptr = 91
	sysNrSchedYield       uintptr = 158
	sysNrNanosleep        uintptr = 162
	sysNrMmap             uintptr = 192
	sysNrSchedGetaffinity uintptr = 242
	sysNrExitGroup        uintptr = 248
	sysNrClockGettime     uintptr = 263
	sysNrGetrandom        uintptr = 384
)

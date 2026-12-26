//go:build llgo && linux && amd64 && !freestanding

package runtime

const (
	sysNrExtRead       uintptr = 0
	sysNrExtFstat      uintptr = 5
	sysNrExtPread64    uintptr = 17
	sysNrExtOpenat     uintptr = 257
	sysNrExtReadlinkat uintptr = 267

	linuxExtStatModeOff = 24
	linuxExtStatUIDOff  = 28
	linuxExtStatSizeOff = 48
)

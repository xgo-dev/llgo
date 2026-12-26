//go:build llgo && linux && arm64 && !freestanding

package runtime

const (
	sysNrExtOpenat     uintptr = 56
	sysNrExtRead       uintptr = 63
	sysNrExtPread64    uintptr = 67
	sysNrExtReadlinkat uintptr = 78
	sysNrExtFstat      uintptr = 80

	linuxExtStatModeOff = 16
	linuxExtStatUIDOff  = 24
	linuxExtStatSizeOff = 48
)

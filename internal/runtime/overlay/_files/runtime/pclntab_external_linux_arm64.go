//go:build llgo && linux && arm64 && !freestanding

package runtime

const (
	sysNrExtOpenat     uintptr = 56
	sysNrExtRead       uintptr = 63
	sysNrExtReadlinkat uintptr = 78
	sysNrExtFstat      uintptr = 80

	linuxExtStatModeOff = 16
	linuxExtStatSizeOff = 48
)

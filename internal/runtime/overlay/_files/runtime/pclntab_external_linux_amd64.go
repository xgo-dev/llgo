//go:build llgo && linux && amd64 && !freestanding

package runtime

const (
	sysNrExtRead       uintptr = 0
	sysNrExtFstat      uintptr = 5
	sysNrExtOpenat     uintptr = 257
	sysNrExtReadlinkat uintptr = 267

	linuxExtStatModeOff = 24
	linuxExtStatSizeOff = 48
)

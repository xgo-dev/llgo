package build

import (
	"fmt"
	"strings"
)

// CRTMode selects the C runtime (CRT) startup and libc contract.
type CRTMode uint8

const (
	// CRTAuto resolves automatically from target and build mode:
	//   - CRTSystem on desktop executables (Darwin, Linux, Windows, and WASI with SDK)
	//   - CRTHostOwned on c-archive, c-shared, and plugin outputs
	//   - CRTNone on embedded/freestanding targets (or WASI without wasi-sdk)
	CRTAuto CRTMode = iota
	// CRTSystem uses the target OS CRT startup and standard C library initialization.
	CRTSystem
	// CRTNone targets freestanding / zero-libc environments without CRT startup.
	// Mixing CRTNone with CGo or external C libraries fails at compile/link time.
	CRTNone
	// CRTHostOwned delegates process entry (main) and CRT/libc initialization to a
	// C/C++ or RTOS host (e.g. c-archive, c-shared, plugin); main is never emitted.
	CRTHostOwned
)

var crtModeNames = [...]string{"auto", "system", "none", "host-owned"}

func (m CRTMode) String() string {
	if int(m) < len(crtModeNames) {
		return crtModeNames[m]
	}
	return fmt.Sprintf("CRTMode(%d)", uint8(m))
}

// Valid reports whether m is a recognized CRTMode constant.
func (m CRTMode) Valid() bool {
	return m <= CRTHostOwned
}

// ParseCRTMode parses a textual CRT mode name ("", "auto", "system", "none",
// "host-owned", "host_owned", "host").
func ParseCRTMode(s string) (CRTMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return CRTAuto, nil
	case "system":
		return CRTSystem, nil
	case "none":
		return CRTNone, nil
	case "host-owned", "host_owned", "host":
		return CRTHostOwned, nil
	default:
		return CRTAuto, fmt.Errorf("build: unsupported CRT mode %q (expected auto|system|none|host-owned)", s)
	}
}

// Canonical Windows MSVC CRT linkage selectors for Config.WindowsCRT.
const (
	WindowsCRTAuto    = ""
	WindowsCRTStatic  = "static"  // /MT: libcmt.lib + libvcruntime.lib + libucrt.lib
	WindowsCRTDynamic = "dynamic" // /MD: msvcrt.lib + vcruntime.lib + ucrt.lib
)

// ParseWindowsCRT normalizes a Windows CRT selector ("", "auto", "static",
// "/MT", "mt", "dynamic", "/MD", "md") to its canonical form ("", "static",
// or "dynamic").
func ParseWindowsCRT(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return WindowsCRTAuto, nil
	case "static", "/mt", "-mt", "mt":
		return WindowsCRTStatic, nil
	case "dynamic", "/md", "-md", "md":
		return WindowsCRTDynamic, nil
	default:
		return "", fmt.Errorf("build: unsupported Windows CRT %q (expected auto|static|/MT|dynamic|/MD)", s)
	}
}

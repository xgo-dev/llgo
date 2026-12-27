package build

import (
	"fmt"
	"strconv"
	"strings"
)

// CRTMode selects the C runtime (CRT) startup and libc contract.
type CRTMode uint8

const (
	// CRTAuto resolves automatically in strict precedence order:
	//   1. Target.CRTMode (e.g. target JSON "crt-mode"), when non-empty.
	//   2. Build mode: ModeCArchive, ModeCShared, and ModePlugin -> CRTHostOwned.
	//   3. Embedded targets: CRTNone if freestanding opt-outs apply (NoDefaultLibs,
	//      Target.Libc=="none", "freestanding" tag, or -nostdlib/-nodefaultlibs/
	//      -nostartfiles flags) or no Target.Libc / CRT startup object is present;
	//      otherwise CRTSystem (e.g. boards declaring libc "picolibc"/"newlib-esp32").
	//   4. WASI/Wasm executables: CRTSystem when wasi-sdk SDKPath or explicit crt1*.o
	//      is configured without freestanding opt-outs; otherwise CRTNone.
	//   5. Desktop executables (Darwin, Linux, Windows): CRTNone when freestanding
	//      opt-outs apply (NoDefaultLibs, Target.Libc=="none", "freestanding" or
	//      "baremetal" tags, or -nostdlib, -nodefaultlibs, -nostartfiles, /NODEFAULTLIB);
	//      otherwise CRTSystem. On Windows, CRTNone omits MSVC CRT libraries while
	//      keeping Win32 OS import libraries unless opted out via NoDefaultLibs,
	//      bare /NODEFAULTLIB, freestanding tags, or non-MSVC triples.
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

// ParseByteSize parses a non-negative byte size with an optional binary unit
// suffix (B, K, KB, KiB, M, MB, MiB, G, GB, GiB). Zero means platform default.
func ParseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("build: empty byte size")
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("build: invalid byte size %q", raw)
	}
	n, err := strconv.ParseUint(s[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("build: invalid byte size %q: %w", raw, err)
	}
	unit := strings.ToUpper(strings.TrimSpace(s[i:]))
	var mul uint64
	switch unit {
	case "", "B":
		mul = 1
	case "K", "KB", "KIB":
		mul = 1 << 10
	case "M", "MB", "MIB":
		mul = 1 << 20
	case "G", "GB", "GIB":
		mul = 1 << 30
	default:
		return 0, fmt.Errorf("build: invalid byte size unit %q", strings.TrimSpace(s[i:]))
	}
	if n > uint64(^uint64(0)>>1)/mul {
		return 0, fmt.Errorf("build: byte size %q overflows int64", raw)
	}
	return int64(n * mul), nil
}

// ParseCoverMode parses a non-empty Go coverage mode ("set", "count", "atomic").
func ParseCoverMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "set":
		return "set", nil
	case "count":
		return "count", nil
	case "atomic":
		return "atomic", nil
	default:
		return "", fmt.Errorf("build: invalid -covermode %q (expected set, count, or atomic)", raw)
	}
}

// ResolveCoverMode resolves the effective coverage mode for a build/test config.
// When raw is empty, it defaults to "atomic" if race is enabled and "set"
// otherwise. Combining race with a non-atomic covermode returns an error.
func ResolveCoverMode(raw string, race bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		if race {
			return "atomic", nil
		}
		return "set", nil
	}
	mode, err := ParseCoverMode(s)
	if err != nil {
		return "", err
	}
	if race && mode != "atomic" {
		return "", fmt.Errorf("build: -covermode must be \"atomic\", not %q, when -race is enabled", mode)
	}
	return mode, nil
}

// ParseCoverPkg splits a comma-separated -coverpkg flag into cleaned patterns.
func ParseCoverPkg(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

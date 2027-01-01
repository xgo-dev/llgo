//go:build unix

package main

import (
	"os"
	"runtime"
	"syscall"
)

func maxRSSBytes(state *os.ProcessState) uint64 {
	if state == nil {
		return 0
	}
	ru, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil || ru.Maxrss <= 0 {
		return 0
	}
	return normalizeRusageMaxRSS(runtime.GOOS, int64(ru.Maxrss))
}

func normalizeRusageMaxRSS(goos string, raw int64) uint64 {
	if raw <= 0 {
		return 0
	}
	// macOS reports ru_maxrss in bytes; Linux and BSDs report it in KiB.
	if goos == "darwin" {
		return uint64(raw)
	}
	return uint64(raw) * 1024
}

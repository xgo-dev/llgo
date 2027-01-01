//go:build !unix

package main

import "os"

func maxRSSBytes(*os.ProcessState) uint64 {
	return 0
}

func normalizeRusageMaxRSS(goos string, raw int64) uint64 {
	if raw <= 0 {
		return 0
	}
	if goos == "darwin" {
		return uint64(raw)
	}
	return uint64(raw) * 1024
}

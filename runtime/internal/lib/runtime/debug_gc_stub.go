//go:build nogc || baremetal || wasm

package runtime

func setCollectorGCPercent(percent int32) int32 {
	previous := llgoGCPercent
	llgoGCPercent = percent
	return previous
}

func setCollectorMemoryLimit(limit int64) int64 {
	out := llgoMemLimit
	if limit >= 0 {
		llgoMemLimit = limit
	}
	return out
}

func freeCollectorOSMemory() {}

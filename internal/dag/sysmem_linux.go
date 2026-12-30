//go:build linux

package dag

import (
	"os"
	"strings"
)

func detectHostMemoryLimitBytes() int64 {
	meminfo, _ := os.ReadFile("/proc/meminfo")
	cgV2, _ := os.ReadFile("/sys/fs/cgroup/memory.max")
	cgV1, _ := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes")
	return parseLinuxMemoryLimits(
		string(meminfo),
		strings.TrimSpace(string(cgV2)),
		strings.TrimSpace(string(cgV1)),
	)
}

//go:build !linux && !darwin && !windows

package dag

func detectHostMemoryLimitBytes() int64 {
	return 0
}

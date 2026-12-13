//go:build !llgo.noheapprofile

package runtime

const (
	heapProfilingDisabled = false
	defaultMemProfileRate = 1
)

//go:build llgo.noheapprofile

package runtime

const (
	heapProfilingDisabled = true
	defaultMemProfileRate = 0
)

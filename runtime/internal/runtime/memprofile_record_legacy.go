//go:build !llgo || baremetal

package runtime

func MemProfilePause() uintptr {
	return 0
}

func MemProfileResume(uintptr) {
}

func recordMemProfileSample(uintptr) {}

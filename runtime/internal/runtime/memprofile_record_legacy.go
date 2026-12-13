//go:build !llgo || baremetal || wasm || llgo.noheapprofile

package runtime

func MemProfilePause() uintptr {
	return 0
}

func MemProfileResume(uintptr) {
}

func recordMemProfileSample(uintptr) {}

//go:build !llgo || baremetal || wasm

package runtime

func MemProfilePause() uintptr {
	return 0
}

func MemProfileResume(uintptr) {
}

func recordMemProfileSample(uintptr) {}

//go:build llgo && !baremetal && (!wasm || llgo.wasm.workers || (wasip1 && llgo.wasi_threads))

package runtime

// Keep the sampling countdown and random state in one native TLS access.
//
//llgointernal:tls
var memProfileState memProfileThreadState

func currentMemProfileState() *memProfileThreadState { return &memProfileState }

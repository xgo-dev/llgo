//go:build llgo && wasm && !baremetal && !llgo.wasm.workers && !(wasip1 && llgo.wasi_threads)

package runtime

var wasmMemProfileState memProfileThreadState

func currentMemProfileState() *memProfileThreadState { return &wasmMemProfileState }

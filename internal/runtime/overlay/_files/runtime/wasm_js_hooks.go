//go:build llgo && freestanding && js && wasm

package runtime

var wasmJSEventHandler func() bool

//go:linkname wasmJSSetEventHandler syscall/js.setEventHandler
//go:nosplit
func wasmJSSetEventHandler(fn func() bool) { wasmJSEventHandler = fn }

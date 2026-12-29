//go:build llgo && js && wasm

package runtime

// Runtime event handler bridge pushed to unmodified GOROOT syscall/js.

var jsEventHandler func() bool

//go:linkname jsSetEventHandler syscall/js.setEventHandler
func jsSetEventHandler(fn func() bool) {
	jsEventHandler = fn
}

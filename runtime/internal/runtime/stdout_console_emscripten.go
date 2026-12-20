//go:build llgo && js && wasm && llgo.wasm.emscripten

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/clite/emscripten"
)

//go:linkname writeStdoutEmscripten os.llgoWriteStdoutEmscripten
func writeStdoutEmscripten(data unsafe.Pointer, size uintptr) (uintptr, uint32) {
	return emscripten.WriteStdout(data, size)
}

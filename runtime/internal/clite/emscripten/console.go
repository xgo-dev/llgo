//go:build llgo && js && wasm && llgo.wasm.emscripten

package emscripten

import (
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// WriteStderr bypasses musl stdio, whose write path does not return when it is
// entered from a freshly switched Asyncify fiber. Emscripten implements stdio
// on this synchronous WASI import, which also preserves print's byte stream.
func WriteStderr(data c.Pointer, size uintptr) {
	writeStderr(data, size)
}

// WriteStdout writes raw bytes directly to stdout through a demand-driven JS
// host bridge (globalThis.fs.writeSync when present, or a streaming UTF-8 line
// buffer that splits only on '\n' so NUL bytes are preserved), returning bytes
// written and a js/wasm syscall.Errno value (0 on success).
func WriteStdout(data c.Pointer, size uintptr) (uintptr, uint32) {
	if uintptr(uint32(size)) != size {
		panic("emscripten: stdout write exceeds uint32 length")
	}
	var written uint32
	errno := llgoEmscriptenStdoutWrite(data, uint32(size), &written)
	return uintptr(written), errno
}

//go:linkname llgoEmscriptenStdoutWrite C.llgo_emscripten_stdout_write
//go:noescape
func llgoEmscriptenStdoutWrite(data c.Pointer, size uint32, written *uint32) uint32

// WriteStderr32 writes a buffer whose length fits both memory widths.
//
//go:linkname WriteStderr32 C.llgo_console_write
//go:noescape
func WriteStderr32(data c.Pointer, size uint32)

//go:linkname WriteStderrByte C.llgo_console_byte
func WriteStderrByte(data uint8)

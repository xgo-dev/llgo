//go:build !wasm || llgo.wasm.emscripten.memory64

package coro

import "unsafe"

const expectedHostAddrSize = int64(unsafe.Sizeof(unsafe.Pointer(nil)))

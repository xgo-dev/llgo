//go:build wasm && !llgo.wasm.emscripten.memory64

package coro

const expectedHostAddrSize int64 = 4

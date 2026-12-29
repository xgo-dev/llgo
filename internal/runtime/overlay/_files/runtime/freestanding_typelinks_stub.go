//go:build llgo && freestanding && !wasm

package runtime

import "unsafe"

func rtRegisterTypelinks(node unsafe.Pointer) { _ = node }

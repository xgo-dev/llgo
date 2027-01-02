//go:build llgo && freestanding && !wasm && !embedded

package runtime

import "unsafe"

func rtRegisterTypelinks(node unsafe.Pointer) { _ = node }

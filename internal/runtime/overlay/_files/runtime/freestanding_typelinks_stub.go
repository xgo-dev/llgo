//go:build llgo && freestanding && !wasm && (!embedded || avr)

package runtime

import "unsafe"

func rtRegisterTypelinks(node unsafe.Pointer) { _ = node }

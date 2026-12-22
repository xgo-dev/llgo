//go:build !wasm

package gc

import "unsafe"

const hostPhysAddrSize = int64(unsafe.Sizeof(unsafe.Pointer(nil)))

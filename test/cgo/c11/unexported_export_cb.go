//go:build cgo && !wasm

package c11

/*
#include <stdint.h>
*/
import "C"

//export unexportedGoTrampoline
func unexportedGoTrampoline(x C.int, ud C.uintptr_t) C.int {
	return x*2 + C.int(ud)
}

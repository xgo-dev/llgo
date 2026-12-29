//go:build cgo && !wasm

package c11

/*
#include <stdint.h>

typedef int (*unexported_cb_t)(int, uintptr_t);

int unexportedGoTrampoline(int x, uintptr_t ud);

static int c_call_unexported_direct(int x, uintptr_t ud) {
	return unexportedGoTrampoline(x, ud);
}

static int c_call_unexported_via_fp(unexported_cb_t cb, int x, uintptr_t ud) {
	return cb(x, ud);
}
*/
import "C"
import "unsafe"

func callUnexportedDirect(x int, ud uintptr) int {
	return int(C.c_call_unexported_direct(C.int(x), C.uintptr_t(ud)))
}

func callUnexportedViaFuncPtr(x int, ud uintptr) int {
	fn := (*[0]byte)(C.unexportedGoTrampoline)
	return int(C.c_call_unexported_via_fp(fn, C.int(x), C.uintptr_t(ud)))
}

func callUnexportedViaTypedefCast(x int, ud uintptr) int {
	fn := C.unexported_cb_t(unsafe.Pointer(C.unexportedGoTrampoline))
	return int(C.c_call_unexported_via_fp(fn, C.int(x), C.uintptr_t(ud)))
}

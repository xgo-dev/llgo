//go:build cgo && !wasm

package c11

/*
#include <stdlib.h>
#include "macro_callback.h"

static int llgo_cgo_add(int a, int b) { return a + b; }
static int llgo_macro_object = 7;
#define LLGO_TEST_OBJECT (&llgo_macro_object)
static int llgo_read_object(const int *p) { return *p; }

typedef struct { int value; } llgo_wrapped_object;
static llgo_wrapped_object *llgo_new_wrapped(int value) {
	llgo_wrapped_object *object = (llgo_wrapped_object *)malloc(sizeof(llgo_wrapped_object));
	object->value = value;
	return object;
}
static int llgo_read_wrapped(const llgo_wrapped_object *object) { return object->value; }
static llgo_wrapped_object llgo_static_wrapped = { 19 };
#define LLGO_TEST_WRAPPED (&llgo_static_wrapped)

typedef int (*llgo_callback_t)(int);
extern int LLGoTestCallback(int);
extern int LLGoTestCallbackCOnly(int);

static int llgo_invoke_callback(llgo_callback_t callback, int value) {
	return callback(value);
}
static int llgo_invoke_export_only(int value) {
	return LLGoTestCallbackCOnly(value);
}
*/
import "C"

import "unsafe"

//export LLGoTestCallback
func LLGoTestCallback(value C.int) C.int {
	return value + 2
}

//export LLGoTestCallbackCOnly
func LLGoTestCallbackCOnly(value C.int) C.int {
	return value + 2
}

func runCgoBasicObjectMacro() string {
	text := C.CString("llgo")
	if C.GoString(text) != "llgo" {
		return "CString/GoString"
	}
	if C.GoStringN(text, 2) != "ll" {
		return "GoStringN"
	}

	bytes := C.CBytes([]byte{1, 2, 3})
	roundTrip := C.GoBytes(bytes, 3)
	if len(roundTrip) != 3 || roundTrip[0] != 1 || roundTrip[2] != 3 {
		return "CBytes/GoBytes"
	}

	if C.llgo_cgo_add(20, 22) != 42 {
		return "cgo wrapper"
	}
	if C.llgo_read_object(C.LLGO_TEST_OBJECT) != 7 {
		return "object-like macro"
	}
	if C.llgo_read_wrapped(C.LLGO_TEST_WRAPPED) != 19 {
		return "struct object-like macro"
	}
	wrapped := C.llgo_new_wrapped(11)
	defer C.free(unsafe.Pointer(wrapped))
	if C.llgo_read_wrapped((*C.llgo_wrapped_object)(unsafe.Pointer(wrapped))) != 11 {
		return "C pointer conversion"
	}

	C.free(unsafe.Pointer(text))
	C.free(bytes)
	return ""
}

func runCgoDeferCallbacks() string {
	memory := C.malloc(64)
	defer C.free(memory)

	if C.llgo_invoke_callback((C.llgo_callback_t)(C.LLGoTestCallback), 40) != 42 {
		return "Go callback"
	}
	if C.llgo_invoke_callback((C.llgo_callback_t)(C.llgo_c_callback), 39) != 42 {
		return "C callback"
	}
	if C.llgo_invoke_export_only(40) != 42 {
		return "C-only exported callback"
	}
	return ""
}

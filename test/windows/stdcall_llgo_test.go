//go:build llgo && windows

package windowstesting

import (
	"testing"
	"unsafe"
)

type initOnce struct {
	value unsafe.Pointer
}

//llgo:stdcall
type initOnceCallback func(*initOnce, unsafe.Pointer, *unsafe.Pointer) int32

//go:linkname initOnceExecuteOnce stdcall.InitOnceExecuteOnce
func initOnceExecuteOnce(*initOnce, initOnceCallback, unsafe.Pointer, *unsafe.Pointer) int32

//go:linkname sleep stdcall.Sleep
func sleep(milliseconds uint32)

var initOnceCallbackCalls int

func recordInitOnce(_ *initOnce, parameter unsafe.Pointer, context *unsafe.Pointer) int32 {
	initOnceCallbackCalls++
	*context = parameter
	return 1
}

func callGoSleep(fn func(uint32), milliseconds uint32) {
	fn(milliseconds)
}

func callGoInitOnceCallback(
	fn func(*initOnce, unsafe.Pointer, *unsafe.Pointer) int32,
	once *initOnce,
	parameter unsafe.Pointer,
	context *unsafe.Pointer,
) int32 {
	return fn(once, parameter, context)
}

func TestStdcallDirectCallAndCallback(t *testing.T) {
	// On windows/386, both calls exercise callee stack cleanup. Repetition makes
	// an incorrect cdecl declaration fail before the callback assertions.
	for range 32 {
		sleep(0)
	}

	initOnceCallbackCalls = 0
	var once initOnce
	token := new(byte)
	var context unsafe.Pointer
	if ok := initOnceExecuteOnce(&once, recordInitOnce, unsafe.Pointer(token), &context); ok == 0 {
		t.Fatal("InitOnceExecuteOnce failed")
	}
	if initOnceCallbackCalls != 1 || context != unsafe.Pointer(token) {
		t.Fatalf("first call: callback calls = %d, context = %p", initOnceCallbackCalls, context)
	}

	context = nil
	if ok := initOnceExecuteOnce(&once, recordInitOnce, nil, &context); ok == 0 {
		t.Fatal("second InitOnceExecuteOnce failed")
	}
	if initOnceCallbackCalls != 1 || context != unsafe.Pointer(token) {
		t.Fatalf("second call reran callback or lost context: calls = %d, context = %p", initOnceCallbackCalls, context)
	}
}

func TestStdcallValuesAsGoFuncs(t *testing.T) {
	for range 32 {
		callGoSleep(sleep, 0)
	}

	initOnceCallbackCalls = 0
	var once initOnce
	token := new(byte)
	var context unsafe.Pointer
	native := initOnceCallback(recordInitOnce)
	if got := native(&once, unsafe.Pointer(token), &context); got != 1 {
		t.Fatalf("direct stdcall callback returned %d, want 1", got)
	}
	if initOnceCallbackCalls != 1 || context != unsafe.Pointer(token) {
		t.Fatalf("direct stdcall callback calls = %d, context = %p", initOnceCallbackCalls, context)
	}

	// Calling a //llgo:stdcall function type via a Go function value uses an
	// explicit closure adapter (direct conversion to a Go func type is rejected
	// by LLGO0202).
	context = nil
	adapted := func(o *initOnce, p unsafe.Pointer, c *unsafe.Pointer) int32 {
		return native(o, p, c)
	}
	if got := callGoInitOnceCallback(adapted, &once, unsafe.Pointer(token), &context); got != 1 {
		t.Fatalf("adapted callback returned %d, want 1", got)
	}
	if initOnceCallbackCalls != 2 || context != unsafe.Pointer(token) {
		t.Fatalf("adapted callback calls = %d, context = %p", initOnceCallbackCalls, context)
	}

	var nilNative initOnceCallback
	if nilNative != nil {
		t.Fatal("zero-value stdcall function is unexpectedly non-nil")
	}
}

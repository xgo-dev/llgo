package main

/*
extern int llgo_lldb_mixed_call(int value);
extern void llgo_lldb_mixed_fault_call(void);
extern void llgo_lldb_c_fault(void);
*/
import "C"

import "os"

//go:noinline
//export llgo_lldb_go_callback
func llgo_lldb_go_callback(value C.int) C.int {
	callbackValue := int32(value) + 2
	println(callbackValue) // LLDB_BREAK: mixed_go_c_callback
	return C.int(callbackValue)
}

//go:noinline
//export llgo_lldb_go_fault_callback
func llgo_lldb_go_fault_callback() {
	C.llgo_lldb_c_fault()
}

func main() {
	if got := int32(C.llgo_lldb_mixed_call(39)); got != 45 {
		panic("mixed Go/C callback returned the wrong value")
	}
	if os.Getenv("LLGO_LLDB_FAULT_TEST") != "" {
		C.llgo_lldb_mixed_fault_call()
	}
}

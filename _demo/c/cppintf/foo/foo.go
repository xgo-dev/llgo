package foo

import (
	"unsafe"
)

type Callback struct {
	Vptr *CallbackVtbl
}

type CallbackVtbl struct {
	Val  unsafe.Pointer
	Calc unsafe.Pointer
}

//go:linkname F C.f
func F(cb *Callback)

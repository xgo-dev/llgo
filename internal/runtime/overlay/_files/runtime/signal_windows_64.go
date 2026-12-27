//go:build llgo && !freestanding && windows && !386

package runtime

import "unsafe"

//llgo:nonblocking
//go:linkname winSetConsoleCtrlHandler stdcall.SetConsoleCtrlHandler
func winSetConsoleCtrlHandler(handler unsafe.Pointer, add int32) int32

//go:nosplit
func rtSigHandlerCodePtr() unsafe.Pointer {
	fn := rtSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

//go:nosplit
func rtSigWinRegisterCtrlHandler() bool {
	h := rtSigHandlerCodePtr()
	if h == nil {
		return false
	}
	return winSetConsoleCtrlHandler(h, 1) != 0
}

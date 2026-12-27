//go:build llgo && !freestanding && windows && 386

package runtime

//llgo:stdcall
type winCtrlHandler func(uint32) int32

//llgo:nonblocking
//go:linkname winSetConsoleCtrlHandler stdcall.SetConsoleCtrlHandler
func winSetConsoleCtrlHandler(handler winCtrlHandler, add int32) int32

//go:nosplit
func rtSigWinRegisterCtrlHandler() bool {
	return winSetConsoleCtrlHandler(rtSigHandler, 1) != 0
}

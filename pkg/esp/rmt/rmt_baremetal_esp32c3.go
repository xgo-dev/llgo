//go:build llgo && baremetal && esp32c3

package rmt

func bmRmtTxChannelCount() int32 { return rmtTxChannelCount }
func bmRmtRxChannelCount() int32 { return rmtRxChannelCount }
func bmRmtRxHWCh(rx int32) int32 { return rx + 2 }
func bmRmtRxStatusAddr(rx int32) uintptr {
	return rmtBase + rmtRegRxStatus + uintptr(rx)*4
}
func bmRmtRxWaddrMask() uint32 { return 0x1FF }

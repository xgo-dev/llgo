//go:build llgo && baremetal && (esp32s31 || esp32s3)

package rmt

func bmRmtTxChannelCount() int32 { return 4 }
func bmRmtRxChannelCount() int32 { return 4 }
func bmRmtRxHWCh(rx int32) int32 { return rx + 4 }
func bmRmtRxStatusAddr(rx int32) uintptr {
	return rmtBase + rmtRegChStatus + uintptr(rx+4)*4
}
func bmRmtRxWaddrMask() uint32 { return 0x3FF }

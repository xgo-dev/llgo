//go:build llgo && baremetal && esp32s3

// Register-level ESP32-S3 DVP camera capture: LCD_CAM CAM block + AHB-GDMA
// RX channel 0 triggered by CAM0. The frame buffer and descriptor chain are
// static, so the DMA sees fixed internal-SRAM addresses.
package camera

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/gdma"
	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

type hwRegs struct{}

var hwReg hwRegs

func (hwRegs) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

const camDescMax = 32

var (
	s_desc  [camDescMax]gdma.Desc
	s_frame [MaxFrameBytes]byte
)

func init_() int32 {
	gdma.Init()
	gdma.ConnectRX(0, 5) // SOC_GDMA_TRIG_PERIPH_CAM0 = 5 on the S3
	return camS3Configure(hwReg, s_cfg)
}

func buildDescs(n int) int {
	off, idx := 0, 0
	base := uintptr(unsafe.Pointer(&s_frame[0]))
	for off < n && idx < camDescMax {
		chunk := n - off
		if chunk > 4095 {
			chunk = 4095
		}
		d := &s_desc[idx]
		d.Set(base+uintptr(off), chunk, 0, false, gdma.OwnDMA)
		d.Next = 0
		if idx > 0 {
			s_desc[idx-1].Link(uintptr(unsafe.Pointer(d)))
		}
		off += chunk
		idx++
	}
	return idx
}

func capture_(buf *byte, n int32, timeoutMs int32) (int32, int32) {
	if buf == nil || n <= 0 || n > MaxFrameBytes {
		return 0, errBadFrame
	}
	gdma.StopRX(0)
	gdma.ResetRX(0)
	if buildDescs(int(n)) == 0 {
		return 0, errBadFrame
	}
	camS3Start(hwReg, int(n))
	gdma.StartRX(0, &s_desc[0])

	if timeoutMs <= 0 {
		timeoutMs = 1000
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		if gdma.RxError(0) != 0 {
			camS3Stop(hwReg)
			gdma.StopRX(0)
			gdma.ClearRX(0, 0x7F)
			return 0, errDMA
		}
		if gdma.RxSucEOF(0) {
			break
		}
		if time.Now().After(deadline) {
			camS3Stop(hwReg)
			gdma.StopRX(0)
			gdma.ClearRX(0, 0x7F)
			return 0, errTimeout
		}
	}
	camS3Stop(hwReg)
	gdma.StopRX(0)
	gdma.ClearRX(0, 0x7F)
	for i := 0; i < int(n); i++ {
		*(*byte)(unsafe.Pointer(uintptr(unsafe.Pointer(buf)) + uintptr(i))) = s_frame[i]
	}
	return n, 0
}

func deinit_() int32 {
	camS3Stop(hwReg)
	gdma.StopRX(0)
	gdma.ResetRX(0)
	camS3DisableClock(hwReg)
	return 0
}

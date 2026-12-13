//go:build llgo && baremetal && linux && arm && esp32c3

package runtime

import (
	"sync/atomic"
	"unsafe"
)

// esp32c3RNGDataReg is SYSCON_RND_DATA_REG (DR_REG_SYSCON_BASE + 0xB0).
// When WiFi/BT RF is enabled the register receives continuous hardware
// entropy (2 bits/APB cycle); wait >16 APB cycles (~64 loop iterations)
// before each 32-bit read so consecutive reads observe fresh entropy rather
// than XOR-cancelling identical values.
const esp32c3RNGDataReg uintptr = 0x600260B0

//go:linkname llgoEntropyFillESP32C3 runtime.llgoEntropyFill
func llgoEntropyFillESP32C3(b []byte) bool {
	reg := (*uint32)(unsafe.Pointer(esp32c3RNGDataReg))
	var sink uint32
	i := 0
	for i < len(b) {
		for j := 0; j < 64; j++ {
			sink += atomic.LoadUint32(reg)
		}
		w := atomic.LoadUint32(reg)
		if w == 0 {
			w = atomic.LoadUint32(reg) ^ sink
		}
		for k := 0; k < 4 && i < len(b); k++ {
			b[i] = byte(w >> uint(8*k))
			i++
		}
	}
	return true
}

//go:build llgo && baremetal && linux && arm && esp32s31

package runtime

import (
	"sync/atomic"
	"unsafe"
)

// esp32s31RNGDataReg is LP_SYSTEM_REG_RNG_DATA_REG (DR_REG_LP_SYS_BASE + 0x1A4).
const esp32s31RNGDataReg uintptr = 0x207001A4

//go:linkname llgoEntropyFillESP32S31 runtime.llgoEntropyFill
func llgoEntropyFillESP32S31(b []byte) bool {
	reg := (*uint32)(unsafe.Pointer(esp32s31RNGDataReg))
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

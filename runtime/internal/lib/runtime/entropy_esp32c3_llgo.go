//go:build llgo && baremetal && linux && arm && esp32c3

package runtime

import (
	"sync/atomic"
	"unsafe"
)

// esp32c3RNGDataReg is SYSCON_RND_DATA_REG (DR_REG_SYSCON_BASE + 0xB0).
// When WiFi/BT RF is enabled the register receives continuous hardware
// entropy (2 bits/APB cycle); spacing reads with a short XOR-accumulate
// loop matches ESP-IDF's esp_random() entropy-drain guard.
const esp32c3RNGDataReg uintptr = 0x600260B0

//go:linkname llgoEntropyFillESP32C3 runtime.llgoEntropyFill
func llgoEntropyFillESP32C3(b []byte) bool {
	reg := (*uint32)(unsafe.Pointer(esp32c3RNGDataReg))
	i := 0
	for i < len(b) {
		var w uint32
		for j := 0; j < 32; j++ {
			w ^= atomic.LoadUint32(reg)
		}
		for k := 0; k < 4 && i < len(b); k++ {
			b[i] = byte(w >> uint(8*k))
			i++
		}
	}
	return true
}

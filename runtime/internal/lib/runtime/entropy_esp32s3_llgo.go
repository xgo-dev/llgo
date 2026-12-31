//go:build llgo && baremetal && linux && arm && esp32s3

package runtime

import (
	"sync/atomic"
	"unsafe"
)

// esp32s3RNGDataReg is WDEV_RND_REG (soc/wdev_reg.h), the ESP32-S3 hardware
// RNG data register in the WDEV block. The register is rated for ~45 kHz
// sampling at 80 MHz APB (1778 APB cycles between reads, ~5300 CPU cycles at
// 240 MHz), so each word spins before the read instead of draining the
// generator faster than it gathers entropy.
const esp32s3RNGDataReg uintptr = 0x6003507C

//go:linkname llgoEntropyFillESP32S3 runtime.llgoEntropyFill
func llgoEntropyFillESP32S3(b []byte) bool {
	reg := (*uint32)(unsafe.Pointer(esp32s3RNGDataReg))
	var sink uint32
	i := 0
	for i < len(b) {
		for j := 0; j < 2000; j++ {
			sink += atomic.LoadUint32(reg)
		}
		w := atomic.LoadUint32(reg) ^ sink
		for k := 0; k < 4 && i < len(b); k++ {
			b[i] = byte(w >> uint(8*k))
			i++
		}
	}
	return true
}

// Package gdma is the register-level AHB-GDMA base the pkg/esp baremetal
// peripheral backends build on. On the ESP32-S31 the I2S controllers hang
// off the HP AHB DMA engine (five channel pairs; gdma_channel.h routes
// I2S0CH0..I2S1CH3 to it), and the baremetal I2S backend uses it to stream
// sample buffers without a CPU copy per word.
//
// It mirrors the slice of the ESP-IDF AHB DMA driver a polled peripheral
// actually needs: controller bring-up (bus clock, register clock,
// interrupt-memory window preset), one-direction channel connect
// (peripheral trigger select), descriptor-chain hand-off and stop/reset,
// and the completion flags the drivers poll. Interrupt handlers are out of
// scope - every consumer drives its channel by polling INT_ST, which the
// hardware keeps filtered by INT_ENA.
//
// The package never allocates: descriptor chains and buffers belong to the
// backend (the I2S backend keeps its chains in static arrays so the DMA
// sees fixed physical addresses; see pkg/esp/i2s/i2s_baremetal.go). The
// Desc type is the IDF's dma_descriptor_t (hal/include/hal/dma_types.h),
// which the hardware walks directly.
package gdma

// Desc is one AHB-DMA descriptor: dma_descriptor_t from
// hal/include/hal/dma_types.h:19-35, 12 bytes, 4-byte aligned. The hardware
// reads and writes these words directly, so keep them out of memory the
// allocator may move.
type Desc struct {
	Dw0  uint32 // size [11:0] | length [23:12] | err_eof b28 | suc_eof b30 | owner b31
	Buf  uint32 // buffer address
	Next uint32 // next descriptor physical address; 0 ends the chain
}

// Buffer ownership (dma_types.h:29-31). The DMA only walks a descriptor
// whose owner bit says DMA.
const (
	OwnCPU uint32 = 0
	OwnDMA uint32 = 1
)

// Set fills the descriptor for one buffer: size is the buffer capacity in
// bytes (1..4095, the engine's per-descriptor limit; it also seeds the
// length field the DMA rewrites for RX), length is the valid byte count
// (TX transmits exactly this many bytes per descriptor), eof marks the
// last descriptor of the chain, owner selects CPU vs DMA access.
func (d *Desc) Set(bufAddr uintptr, size, length int, eof bool, owner uint32) {
	dw0 := uint32(size)&0xfff | (uint32(length)&0xfff)<<12 | owner<<31
	if eof {
		dw0 |= 1 << 30
	}
	d.Dw0 = dw0
	d.Buf = uint32(bufAddr)
}

// Link points the descriptor at the next one (physical address).
func (d *Desc) Link(next uintptr) {
	d.Next = uint32(next)
}

// Length reports the valid byte count (the DMA rewrites it for RX; the CPU
// sets it for TX via Set).
func (d *Desc) Length() int {
	return int(d.Dw0>>12) & 0xfff
}

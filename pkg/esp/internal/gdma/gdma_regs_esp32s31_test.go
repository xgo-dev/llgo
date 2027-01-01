//go:build esp32s31 && !(llgo && baremetal)

package gdma

import (
	"slices"
	"testing"
	"unsafe"
)

type s31DMAWrite struct {
	addr uintptr
	val  uint32
}

type s31DMARegs struct {
	words  map[uintptr]uint32
	writes []s31DMAWrite
}

func (r *s31DMARegs) read(addr uintptr) uint32 { return r.words[addr] }
func (r *s31DMARegs) write(addr uintptr, v uint32) {
	r.words[addr] = v
	r.writes = append(r.writes, s31DMAWrite{addr, v})
}
func (r *s31DMARegs) set(addr uintptr, bits uint32)   { r.write(addr, r.read(addr)|bits) }
func (r *s31DMARegs) clear(addr uintptr, bits uint32) { r.write(addr, r.read(addr)&^bits) }

func TestS31GDMAInitAndStart(t *testing.T) {
	// HP_SYS_CLKRST_AHB_PDMA_CTRL0 and AHB_DMA_MISC_CONF from the S31
	// IDF headers. Keep unrelated bits set to check read-modify-write.
	r := s31DMARegs{words: map[uintptr]uint32{0x2058707c: 4, 0x203430a4: 0x20}}
	gdmaChipInit(&r)

	var rx, tx Desc
	gdmaChipStartRX(&r, 2, &rx)
	gdmaChipStartTX(&r, 1, &tx)
	// S31 has separate full 32-bit LINK_ADDR registers; IN starts at bit
	// 2, OUT at bit 1. The address must be programmed before the pulse.
	want := []s31DMAWrite{
		{0x2058707c, 5}, {0x203430a4, 0x28}, {0x203430a4, 0x29}, {0x203430a4, 0x28},
		{0x20343600, 0x2f000000}, {0x20343604, 0x53ffffff},
		{0x20343314, uint32(uintptr(unsafe.Pointer(&rx)))}, {0x20343310, 4},
		{0x20343294, uint32(uintptr(unsafe.Pointer(&tx)))}, {0x20343290, 2},
	}
	if !slices.Equal(r.writes, want) {
		t.Fatalf("register writes = %#x, want %#x", r.writes, want)
	}
	// Interrupts use their own compact bank, not the transfer stride.
	if got := inIntBlk(2, gdmaRegInIntSt); got != 0x20343024 {
		t.Fatalf("IN channel 2 interrupt status = %#x", got)
	}
	if got := outIntBlk(1, gdmaRegOutIntSt); got != 0x20343064 {
		t.Fatalf("OUT channel 1 interrupt status = %#x", got)
	}
	if PeriI2S0() != 1 || PeriI2S1() != 5 {
		t.Fatal("wrong S31 AHB-GDMA I2S trigger IDs")
	}
}

func TestS31GDMAExhaustion(t *testing.T) {
	saved := chInUse
	t.Cleanup(func() { chInUse = saved })
	clear(chInUse[:])
	for want := range 5 {
		if ch, ok := Alloc(); !ok || ch != want {
			t.Fatalf("Alloc = %d, %v; want channel %d", ch, ok, want)
		}
	}
	for _, invalid := range []int{-1, 5} {
		Free(invalid)
		if ch, ok := Alloc(); ch != -1 || ok {
			t.Fatalf("Alloc after Free(%d) = %d, %v; want exhaustion", invalid, ch, ok)
		}
	}
	Free(4)
	if ch, ok := Alloc(); !ok || ch != 4 {
		t.Fatalf("Alloc after Free(4) = %d, %v", ch, ok)
	}
}

//go:build esp32c3

// Host checks for the C3 AHB-GDMA register table.
package gdma

import (
	"testing"
	"unsafe"
)

func TestGDMARegisterBaseC3(t *testing.T) {
	if gdmaBase != 0x6003F000 {
		t.Fatalf("gdmaBase = %#x, want 0x6003F000", gdmaBase)
	}
	if gdmaChStride != 0xC0 || gdmaInBaseOff != 0x70 || gdmaOutBaseOff != 0xD0 {
		t.Fatalf("gdma stride/base = %#x/%#x/%#x", gdmaChStride, gdmaInBaseOff, gdmaOutBaseOff)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"IN_CONF0", gdmaRegInConf0, 0x00},
		{"IN_LINK", gdmaRegInLink, 0x10},
		{"IN_PERI_SEL", gdmaRegInPeriSel, 0x30},
		{"OUT_CONF0", gdmaRegOutConf0, 0x00},
		{"OUT_LINK", gdmaRegOutLink, 0x10},
		{"OUT_PERI_SEL", gdmaRegOutPeriSel, 0x30},
		{"INT_RAW", gdmaRegInIntRaw, 0x00},
		{"INT_ST", gdmaRegInIntSt, 0x04},
		{"INT_ENA", gdmaRegInIntEna, 0x08},
		{"INT_CLR", gdmaRegInIntClr, 0x0C},
		{"MISC_CONF", gdmaMiscConf, 0x44},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if inBlk(1, gdmaRegInConf0) != 0x6003F000+0x70+0xC0 {
		t.Errorf("inBlk(1) = %#x", inBlk(1, gdmaRegInConf0))
	}
	if outBlk(1, gdmaRegOutConf0) != 0x6003F000+0xD0+0xC0 {
		t.Errorf("outBlk(1) = %#x", outBlk(1, gdmaRegOutConf0))
	}
	if inIntBlk(2, gdmaRegInIntSt) != 0x6003F000+2*0x10+0x04 {
		t.Errorf("inIntBlk(2) = %#x", inIntBlk(2, gdmaRegInIntSt))
	}
	if outIntBlk(2, gdmaRegOutIntSt) != inIntBlk(2, gdmaRegInIntSt) {
		t.Errorf("outIntBlk(2) = %#x, want the shared channel interrupt block", outIntBlk(2, gdmaRegOutIntSt))
	}
}

func TestGDMAFieldBitsC3(t *testing.T) {
	if gdmaInRst != 1<<0 || gdmaOutRst != 1<<0 {
		t.Fatal("reset bits drifted")
	}
	if gdmaInLinkStop != 1<<21 || gdmaInLinkStart != 1<<22 || gdmaInLinkPark != 1<<24 {
		t.Fatal("IN_LINK control bits drifted")
	}
	if gdmaOutLinkStop != 1<<20 || gdmaOutLinkStart != 1<<21 || gdmaOutLinkPark != 1<<23 {
		t.Fatal("OUT_LINK control bits drifted")
	}
	if gdmaLinkAddrMsk != 0xFFFFF {
		t.Fatal("link address mask drifted")
	}
	if gdmaOutAutoWrback != 1<<2 || gdmaOutEOFMode != 1<<3 || gdmaOutDscrBurst != 1<<4 {
		t.Fatal("OUT_CONF0 fields drifted")
	}
	if gdmaMiscClkEn != 1<<3 || sysDmaClkEn != 1<<6 || sysDmaRst != 1<<6 ||
		sysPeripClkEn1 != 0x14 || sysPeripRstEn1 != 0x1C {
		t.Fatal("clock/reset facts drifted")
	}
	if gdmaIntRxSucEOF != 1<<1 || gdmaIntRxErrEOF != 1<<2 || gdmaIntTxTotalEOF != 1<<8 ||
		gdmaIntTxEOF != 1<<4 || gdmaIntTxDone != 1<<3 || gdmaIntRxDone != 1<<0 {
		t.Fatal("interrupt bits drifted")
	}
	if gdmaIntRxDescErr != 1<<5 || gdmaIntRxDescEmpty != 1<<7 || gdmaIntRxOvf != 1<<9 ||
		gdmaIntRxUdf != 1<<10 || gdmaIntTxDescErr != 1<<6 || gdmaIntTxOvf != 1<<11 || gdmaIntTxUdf != 1<<12 {
		t.Fatal("error interrupt bits drifted")
	}
	if gdmaPeriSelMask != 0x3F || gdmaPeriNone != 0x3F {
		t.Fatal("peri select mask drifted")
	}
	if gdmaPeriI2S0 != 3 {
		t.Fatalf("I2S0 trigger id = %d, want 3", gdmaPeriI2S0)
	}
	if gdmaChanPairs != 3 {
		t.Fatalf("channel pair count = %d, want 3", gdmaChanPairs)
	}
}

func TestGDMAAllocC3(t *testing.T) {
	for i := range chInUse {
		chInUse[i] = false
	}
	seen := map[int]bool{}
	for i := 0; i < gdmaChanPairs; i++ {
		ch, ok := Alloc()
		if !ok || ch < 0 || ch >= gdmaChanPairs || seen[ch] {
			t.Fatalf("Alloc #%d = %d, %v", i, ch, ok)
		}
		seen[ch] = true
	}
	if _, ok := Alloc(); ok {
		t.Fatal("Alloc past capacity succeeded")
	}
	Free(2)
	if ch, ok := Alloc(); !ok || ch != 2 {
		t.Fatalf("Alloc after Free(2) = %d, %v", ch, ok)
	}
	Free(-1)
	Free(gdmaChanPairs)
}

// fakeGDMA is a plain word map standing in for the register window: set and
// clear are the read-modify-write pairs the mmio accessors perform.
type fakeGDMA struct {
	words map[uintptr]uint32
}

func newFakeGDMA() *fakeGDMA { return &fakeGDMA{words: map[uintptr]uint32{}} }

func (f *fakeGDMA) read(addr uintptr) uint32        { return f.words[addr] }
func (f *fakeGDMA) write(addr uintptr, v uint32)    { f.words[addr] = v }
func (f *fakeGDMA) set(addr uintptr, mask uint32)   { f.words[addr] |= mask }
func (f *fakeGDMA) clear(addr uintptr, mask uint32) { f.words[addr] &^= mask }

// TestGDMAStartC3 drives the C3 start sequence through the register window:
// the clock gate and reset pulse, and the link address plus start bit the
// RX/TX engines read out of IN_LINK / OUT_LINK.
func TestGDMAStartC3(t *testing.T) {
	r := newFakeGDMA()
	gdmaChipInit(r)
	if r.words[sysBase+sysPeripClkEn1]&sysDmaClkEn == 0 {
		t.Fatal("gdmaChipInit did not gate the DMA bus clock")
	}
	if r.words[sysBase+sysPeripRstEn1]&sysDmaRst != 0 {
		t.Fatal("gdmaChipInit left the DMA reset asserted")
	}
	if r.words[gdmaBase+gdmaMiscConf]&gdmaMiscClkEn == 0 {
		t.Fatal("gdmaChipInit did not force the register clock on")
	}

	var head Desc
	want := uint32(uintptr(unsafe.Pointer(&head))) & gdmaLinkAddrMsk
	r.words[inBlk(2, gdmaRegInLink)] = 0xFFFFF // stale address bits get replaced
	gdmaChipStartRX(r, 2, &head)
	in := r.words[inBlk(2, gdmaRegInLink)]
	if in&gdmaLinkAddrMsk != want || in&gdmaInLinkStart == 0 {
		t.Fatalf("RX link = %#x, want addr %#x with the start bit set", in, want)
	}

	gdmaChipStartTX(r, 1, &head)
	out := r.words[outBlk(1, gdmaRegOutLink)]
	if out&gdmaLinkAddrMsk != want || out&gdmaOutLinkStart == 0 {
		t.Fatalf("TX link = %#x, want addr %#x with the start bit set", out, want)
	}

	if PeriI2S0() != gdmaPeriI2S0 || PeriI2S1() != gdmaPeriI2S1 {
		t.Fatal("I2S trigger id accessors drifted")
	}
}

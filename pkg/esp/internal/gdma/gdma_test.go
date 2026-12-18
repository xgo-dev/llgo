//go:build esp32s31

// Host checks for the S31 AHB-GDMA register table (the file carries only
// the chip tag, so a hosted `go test -tags esp32s31` compiles it). Every
// expected value is cross-checked against the IDF headers cited in the
// source files.
package gdma

import "testing"

// TestGDMARegisterBase pins the windows and offsets the driver touches.
func TestGDMARegisterBase(t *testing.T) {
	if gdmaBase != 0x20343000 {
		t.Fatalf("gdmaBase = %#x, want 0x20343000 (reg_base.h:11)", gdmaBase)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"MISC_CONF", gdmaRegMiscConf, 0xA4},
		{"INTR_MEM_START", gdmaRegIntrMemStart, 0x600},
		{"INTR_MEM_END", gdmaRegIntrMemEnd, 0x604},
		{"IN_INT_RAW", gdmaRegInIntRaw, 0x000},
		{"IN_INT_ENA", gdmaRegInIntEna, 0x008},
		{"OUT_INT_RAW", gdmaRegOutIntRaw, 0x050},
		{"OUT_INT_CLR", gdmaRegOutIntClr, 0x05C},
		{"IN_CONF0", gdmaRegInConf0, 0x100},
		{"IN_LINK", gdmaRegInLink, 0x110},
		{"IN_LINK_ADDR", gdmaRegInLinkAddr, 0x114},
		{"IN_PERI_SEL", gdmaRegInPeriSel, 0x138},
		{"OUT_CONF0", gdmaRegOutConf0, 0x180},
		{"OUT_LINK", gdmaRegOutLink, 0x190},
		{"OUT_LINK_ADDR", gdmaRegOutLinkAddr, 0x194},
		{"OUT_PERI_SEL", gdmaRegOutPeriSel, 0x1B8},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if gdmaChStride != 0x100 || gdmaIntStride != 0x10 {
		t.Fatalf("channel strides = %#x/%#x, want 0x100/0x10 (ahb_dma_reg.h ch0 vs ch2)",
			gdmaChStride, gdmaIntStride)
	}
}

// TestGDMAFieldBits pins the field masks the driver drives.
func TestGDMAFieldBits(t *testing.T) {
	// IN int order: done, suc_eof, err_eof, dscr_err, dscr_empty, ovf, udf
	// (ahb_dma_struct.h in_int_raw_chn).
	if gdmaIntRxSucEOF != 1<<1 || gdmaIntRxDescEmpty != 1<<4 || gdmaIntRxUdf != 1<<6 {
		t.Fatal("IN interrupt bits drifted (ahb_dma_struct.h in_int_raw_chn)")
	}
	// OUT int order: done, eof, dscr_err, total_eof, ovf, udf.
	if gdmaIntTxEOF != 1<<1 || gdmaIntTxTotalEOF != 1<<3 || gdmaIntTxUdf != 1<<5 {
		t.Fatal("OUT interrupt bits drifted (ahb_dma_struct.h out_int_raw_chn)")
	}
	// LINK asymmetry: IN carries auto_ret at b0 so start sits at b2; OUT
	// starts at b1 (ahb_dma_struct.h:472-497,649-667; ahb_dma_ll.h:251+529).
	if gdmaInLinkStart != 1<<2 || gdmaInLinkStop != 1<<1 || gdmaInLinkPark != 1<<4 {
		t.Fatal("IN_LINK bits drifted")
	}
	if gdmaOutLinkStart != 1<<1 || gdmaOutLinkStop != 1<<0 || gdmaOutLinkPark != 1<<3 {
		t.Fatal("OUT_LINK bits drifted")
	}
	if gdmaMiscClkEn != 1<<3 || gdmaMiscAhbmRst != 1<<0 {
		t.Fatal("MISC_CONF bits drifted (ahb_dma_struct.h:362,373)")
	}
	if gdmaPeriSelMask != 0x3F || gdmaPeriNone != 0x3F {
		t.Fatal("peri select mask drifted (ahb_dma_struct.h:1348)")
	}
	if gdmaPeriI2S0 != 1 || gdmaPeriI2S1 != 5 {
		t.Fatal("I2S trigger ids drifted (gdma_channel.h I2S0Ch0=1, I2S1Ch0=5)")
	}
	if hpAhbPdmaSysClkEn != 1<<0 || hpAhbPdmaRstEn != 1<<1 {
		t.Fatal("AHB_PDMA clock bits drifted (hp_sys_clkrst_reg.h:1291-1304)")
	}
}

// TestGDMAChannelMath pins the per-channel address computation.
func TestGDMAChannelMath(t *testing.T) {
	if got := inBlk(2, gdmaRegInConf0); got != 0x20343000+0x300 {
		t.Fatalf("IN_CONF0 ch2 = %#x, want 0x20343300 (stride 0x100)", got)
	}
	if got := outBlk(2, gdmaRegOutConf0); got != 0x20343000+0x380 {
		t.Fatalf("OUT_CONF0 ch2 = %#x, want 0x20343380", got)
	}
	if got := gdmaBase + gdmaRegInIntEna + 3*gdmaIntStride; got != 0x20343000+0x008+3*0x10 {
		t.Fatalf("IN_INT_ENA ch3 = %#x, want 0x20343038 (stride 0x10)", got)
	}
}

// TestGDMAAlloc hands out each pair once, then reports exhaustion and
// hands them back.
func TestGDMAAlloc(t *testing.T) {
	seen := map[int]bool{}
	for i := 0; i < gdmaChanPairs; i++ {
		ch, ok := Alloc()
		if !ok || seen[ch] {
			t.Fatalf("Alloc %d: got ch=%d ok=%v (dup or failed)", i, ch, ok)
		}
		seen[ch] = true
	}
	if _, ok := Alloc(); ok {
		t.Fatal("Alloc succeeded past gdmaChanPairs")
	}
	Free(2)
	ch, ok := Alloc()
	if !ok || ch != 2 {
		t.Fatalf("re-Alloc after Free = %d,%v want 2,true", ch, ok)
	}
	for ch := range seen {
		Free(ch)
	}
}

// TestDescEncode pins descriptor encoding (dma_types.h:19-35).
func TestDescEncode(t *testing.T) {
	if got := dw0Encode(1920, 1920, true, OwnDMA); got != 0x780780|1<<30|1<<31 {
		t.Fatalf("dw0Encode full 1920B eof = %#x, want size 0x780 in both halves + flags", got)
	}
	if got := dw0Encode(16, 5, false, OwnCPU); got != 16|5<<12 {
		t.Fatalf("dw0Encode partial = %#x, want length 5 in [23:12]", got)
	}
	var d Desc
	d.Set(0x20001000, 512, 512, false, OwnDMA)
	if d.Dw0 != dw0Encode(512, 512, false, OwnDMA) || d.Buf != 0x20001000 {
		t.Fatalf("Desc.Set = %#x/%#x", d.Dw0, d.Buf)
	}
	if d.Length() != 512 {
		t.Fatalf("Length = %d", d.Length())
	}
	// A short TX transfer packs length != size (the engine sends exactly
	// length bytes of the buffer).
	d.Set(0x20001000, 1920, 700, true, OwnDMA)
	if d.Length() != 700 || d.Dw0>>30&1 != 1 {
		t.Fatalf("Desc.Set short tx = %#x (len %d)", d.Dw0, d.Length())
	}
}

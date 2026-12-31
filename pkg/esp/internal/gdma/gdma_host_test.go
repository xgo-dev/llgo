package gdma

import "testing"

func TestDescSetLinkLength(t *testing.T) {
	var d Desc
	d.Set(0x20001000, 512, 300, true, OwnDMA)
	if d.Buf != 0x20001000 {
		t.Errorf("Buf = %#x", d.Buf)
	}
	if d.Length() != 300 {
		t.Errorf("Length = %d, want 300", d.Length())
	}
	if d.Dw0>>31 != OwnDMA || d.Dw0>>30&1 != 1 {
		t.Errorf("Dw0 = %#x, want owner and eof set", d.Dw0)
	}
	// Fields wider than 12 bits are masked.
	d.Set(0x1, 0x1fff, 0x1abc, false, OwnCPU)
	if d.Length() != 0xabc {
		t.Errorf("masked Length = %#x, want 0xabc", d.Length())
	}
	if d.Dw0>>31 != 0 || d.Dw0>>30&1 != 0 {
		t.Errorf("Dw0 = %#x, want owner and eof clear", d.Dw0)
	}
	d.Link(0x20002000)
	if d.Next != 0x20002000 {
		t.Errorf("Next = %#x", d.Next)
	}
}

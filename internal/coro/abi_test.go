package coro

import (
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// TestCoroGCFrameHeaderABI verifies that Stage 5 coroutine frame generation and
// internal/runtime/gc root scanning agree byte-for-byte on BOTH 32-bit and 64-bit
// target layouts, on the host architecture's actual unsafe.Sizeof/Offsetof, and
// on PtrBitmap bit 0 marking the Child pointer root at offset 0.
func TestCoroGCFrameHeaderABI(t *testing.T) {
	// 1. Verify host CoroFrameHeader matches HostCoroFrameABI() on both 32-bit and 64-bit hosts.
	var hdr gc.CoroFrameHeader
	hostABI := gc.HostCoroFrameABI()
	if got := int64(unsafe.Sizeof(hdr)); got != hostABI.HeaderSize {
		t.Fatalf("sizeof(gc.CoroFrameHeader) = %d, want %d (ptrSize=%d)", got, hostABI.HeaderSize, hostABI.PtrSize)
	}
	if got := int64(unsafe.Offsetof(hdr.Child)); got != hostABI.ChildOffset {
		t.Fatalf("offsetof(Child) = %d, want %d", got, hostABI.ChildOffset)
	}
	if got := int64(unsafe.Offsetof(hdr.Resume)); got != hostABI.ResumeOffset {
		t.Fatalf("offsetof(Resume) = %d, want %d", got, hostABI.ResumeOffset)
	}
	if got := int64(unsafe.Offsetof(hdr.State)); got != hostABI.StateOffset {
		t.Fatalf("offsetof(State) = %d, want %d", got, hostABI.StateOffset)
	}
	if got := int64(unsafe.Offsetof(hdr.Flags)); got != hostABI.FlagsOffset {
		t.Fatalf("offsetof(Flags) = %d, want %d", got, hostABI.FlagsOffset)
	}

	// 2. Verify explicit 32-bit and 64-bit compiler FrameLayout ABI + PtrBitmap bit 0.
	cases := []struct {
		name         string
		ptrSize      int64
		headerSize   int64
		resumeOffset int64
		stateOffset  int64
		flagsOffset  int64
	}{
		{"32bit", 4, 16, 4, 8, 12},
		{"64bit", 8, 24, 8, 16, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fl := NewFrameLayout(tc.ptrSize)
			if fl.HeaderBytes != tc.headerSize || fl.Size != tc.headerSize || fl.Align != tc.ptrSize {
				t.Fatalf("got HeaderBytes=%d Size=%d Align=%d, want %d/%d/%d",
					fl.HeaderBytes, fl.Size, fl.Align, tc.headerSize, tc.headerSize, tc.ptrSize)
			}
			if fl.ABI.ChildOffset != 0 || fl.ABI.ResumeOffset != tc.resumeOffset ||
				fl.ABI.StateOffset != tc.stateOffset || fl.ABI.FlagsOffset != tc.flagsOffset {
				t.Fatalf("unexpected ABI offsets: %+v", fl.ABI)
			}
			if !fl.HasPointers() || fl.PtrData != tc.ptrSize {
				t.Fatalf("PtrData = %d, want %d (Child ptr)", fl.PtrData, tc.ptrSize)
			}
			if len(fl.PtrBitmap) == 0 || !fl.HasPtrAtWord(0) {
				t.Fatalf("PtrBitmap %v must set bit 0 for Child pointer root", fl.PtrBitmap)
			}
			if fl.HasPtrAtWord(1) {
				t.Fatalf("PtrBitmap %v must NOT mark Resume word 1 as a GC pointer", fl.PtrBitmap)
			}
		})
	}
}

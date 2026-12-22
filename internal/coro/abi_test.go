package coro

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// TestCoroGCFrameHeaderABI verifies that Stage 5 coroutine frame generation and
// internal/runtime/gc root scanning agree byte-for-byte across all three LLGo
// target data models (ILP32, Wasm32 W32/J32 with 64-bit Go word storage & 32-bit
// physical addresses, and LP64/J64), on the host architecture's actual
// unsafe.Sizeof/Offsetof (including GOOS=wasip1 GOARCH=wasm and GOOS=linux GOARCH=386),
// and on PtrBitmap bit 0 marking the Child pointer root at word 0.
func TestCoroGCFrameHeaderABI(t *testing.T) {
	// 1. Verify host CoroFrameHeader matches HostCoroFrameABI() on 32-bit, Wasm32, and 64-bit hosts.
	var hdr gc.CoroFrameHeader
	hostABI := gc.HostCoroFrameABI()
	if runtime.GOARCH == "wasm" {
		if hostABI.WordSize != 8 || hostABI.AddrSize != 4 || hostABI.HeaderSize != 24 {
			t.Fatalf("wasm host ABI = %+v, want WordSize=8 AddrSize=4 HeaderSize=24", hostABI)
		}
	}
	hostFL := NewFrameLayout(hostABI.WordSize, hostABI.AddrSize)
	if hostFL.ABI != hostABI {
		t.Fatalf("NewFrameLayout(host) ABI = %+v, want %+v", hostFL.ABI, hostABI)
	}
	if got := int64(unsafe.Sizeof(hdr)); got != hostABI.HeaderSize {
		t.Fatalf("sizeof(gc.CoroFrameHeader) = %d, want %d (wordSize=%d)", got, hostABI.HeaderSize, hostABI.WordSize)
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

	// 2. Verify all three target data models explicitly:
	//    - 32bit_ilp32 (386, Cortex-M, riscv32): WordSize=4, AddrSize=4 -> 16B header, Resume@4, State@8, Flags@12
	//    - wasm32_w32_j32 (wasip1/wasm, js/wasm): WordSize=8, AddrSize=4 -> 24B header, Resume@8, State@16, Flags@20
	//    - 64bit_lp64 (amd64, arm64, J64):       WordSize=8, AddrSize=8 -> 24B header, Resume@8, State@16, Flags@20
	cases := []struct {
		name         string
		wordSize     int64
		addrSize     int64
		headerSize   int64
		resumeOffset int64
		stateOffset  int64
		flagsOffset  int64
	}{
		{"32bit_ilp32", 4, 4, 16, 4, 8, 12},
		{"wasm32_w32_j32", 8, 4, 24, 8, 16, 20},
		{"64bit_lp64", 8, 8, 24, 8, 16, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fl := NewFrameLayout(tc.wordSize, tc.addrSize)
			if fl.HeaderBytes != tc.headerSize || fl.Size != tc.headerSize || fl.Align != tc.wordSize {
				t.Fatalf("got HeaderBytes=%d Size=%d Align=%d, want %d/%d/%d",
					fl.HeaderBytes, fl.Size, fl.Align, tc.headerSize, tc.headerSize, tc.wordSize)
			}
			if fl.ABI.WordSize != tc.wordSize || fl.ABI.AddrSize != tc.addrSize {
				t.Fatalf("got WordSize=%d AddrSize=%d, want %d/%d",
					fl.ABI.WordSize, fl.ABI.AddrSize, tc.wordSize, tc.addrSize)
			}
			if fl.ABI.ChildOffset != 0 || fl.ABI.ResumeOffset != tc.resumeOffset ||
				fl.ABI.StateOffset != tc.stateOffset || fl.ABI.FlagsOffset != tc.flagsOffset {
				t.Fatalf("unexpected ABI offsets: %+v", fl.ABI)
			}
			if !fl.HasPointers() || fl.PtrData != tc.wordSize {
				t.Fatalf("PtrData = %d, want %d (Child ptr storage width)", fl.PtrData, tc.wordSize)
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

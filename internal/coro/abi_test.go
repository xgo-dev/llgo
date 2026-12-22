package coro

import (
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// TestCoroGCFrameHeaderABI verifies that Stage 5 coroutine frame generation and
// internal/runtime/gc root scanning agree byte-for-byte on the 24-byte header
// layout and pointer-first invariants.
func TestCoroGCFrameHeaderABI(t *testing.T) {
	var hdr gc.CoroFrameHeader
	if got := unsafe.Sizeof(hdr); got != gc.CoroFrameHeaderSize {
		t.Fatalf("sizeof(gc.CoroFrameHeader) = %d, want %d", got, gc.CoroFrameHeaderSize)
	}
	if got := unsafe.Offsetof(hdr.Child); got != gc.CoroFrameChildOffset {
		t.Fatalf("offsetof(Child) = %d, want %d", got, gc.CoroFrameChildOffset)
	}
	if got := unsafe.Offsetof(hdr.Resume); got != gc.CoroFrameResumeOffset {
		t.Fatalf("offsetof(Resume) = %d, want %d", got, gc.CoroFrameResumeOffset)
	}
	if got := unsafe.Offsetof(hdr.State); got != gc.CoroFrameStateOffset {
		t.Fatalf("offsetof(State) = %d, want %d", got, gc.CoroFrameStateOffset)
	}
	if got := unsafe.Offsetof(hdr.Flags); got != gc.CoroFrameFlagsOffset {
		t.Fatalf("offsetof(Flags) = %d, want %d", got, gc.CoroFrameFlagsOffset)
	}

	fl := NewFrameLayout()
	if fl.HeaderBytes != gc.CoroFrameHeaderSize {
		t.Fatalf("FrameLayout.HeaderBytes = %d, want %d", fl.HeaderBytes, gc.CoroFrameHeaderSize)
	}
	if !fl.HasPointers() || fl.PtrData != int64(unsafe.Sizeof(hdr.Child)) {
		t.Fatalf("empty FrameLayout must cover Child ptr at offset 0: PtrData=%d", fl.PtrData)
	}
}

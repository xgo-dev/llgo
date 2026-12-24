package lir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

func TestSharedEncodingContracts(t *testing.T) {
	if lir.FCmpUNE != 13 {
		t.Fatalf("FCmpUNE = %d, want 13", lir.FCmpUNE)
	}
	packed := lir.PackAtomicRMW(lir.RMWAdd, lir.OrderSeqCst)
	if !lir.IsPackedAtomicRMW(packed) {
		t.Fatalf("IsPackedAtomicRMW(%#x) = false, want true", packed)
	}
	op, ord := lir.UnpackAtomicRMW(packed)
	if op != lir.RMWAdd || ord != lir.OrderSeqCst {
		t.Fatalf("UnpackAtomicRMW = (%v, %v), want (RMWAdd, OrderSeqCst)", op, ord)
	}
	packedUnord := lir.PackAtomicRMW(lir.RMWAdd, lir.OrderUnordered)
	if !lir.IsPackedAtomicRMW(packedUnord) || packedUnord == lir.AtomicMonotonic {
		t.Fatalf("PackAtomicRMW(RMWAdd, OrderUnordered) = %#x collided with bare ordering", packedUnord)
	}
	if lir.IsPackedAtomicRMW(lir.AtomicUnordered) || lir.IsPackedAtomicRMW(lir.AtomicMonotonic) || lir.IsPackedAtomicRMW(lir.AtomicSeqCst) {
		t.Fatal("bare atomic orderings must not report IsPackedAtomicRMW == true")
	}
	if uOp, uOrd := lir.UnpackAtomicRMW(packedUnord); uOp != lir.RMWAdd || uOrd != lir.OrderUnordered {
		t.Fatalf("UnpackAtomicRMW(packedUnord) = (%v, %v), want (RMWAdd, OrderUnordered)", uOp, uOrd)
	}
	if err := lir.ValidateCmpXchgOrder(lir.OrderAcqRel, lir.OrderAcquire); err != nil {
		t.Fatalf("valid cmpxchg order rejected: %v", err)
	}
	if err := lir.ValidateCmpXchgOrder(lir.OrderAcquire, lir.OrderSeqCst); err == nil {
		t.Fatal("expected failure ordering stronger than success to be rejected")
	}
	for _, align := range []int64{1, 2, 8, 16, 4096} {
		if got := lir.DecodeAlignFlag(lir.EncodeAlignFlag(align)); got != align {
			t.Fatalf("align round-trip(%d) = %d", align, got)
		}
	}
	enc := lir.EncodeInlineAsm("syscall", "={rax},{rax}")
	tmpl, cons, ok := lir.DecodeInlineAsm(enc)
	if !ok || tmpl != "syscall" || cons != "={rax},{rax}" {
		t.Fatalf("inline asm round-trip = (%q, %q, %v)", tmpl, cons, ok)
	}
}

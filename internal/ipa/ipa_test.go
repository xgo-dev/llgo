package ipa

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

// TestSliceHashReuseAndDevirtInvalidationAcrossTestBinaries models the exact
// cross-test-binary cache boundary:
//   - Package `p` invokes an interface slot `Reader.Read#0`.
//   - `a.test` links only implementation `A` -> monomorphic devirtualization to `A.Read`.
//   - `a2.test` links the same closed-world assumptions for `p` -> MUST reuse `p.o`.
//   - `b.test` links both `A` and `B` -> bimorphic `{A.Read, B.Read}` -> MUST invalidate
//     `p.o` while still sharing Stage 1-2 L1/L2 outputs.
func TestSliceHashReuseAndDevirtInvalidationAcrossTestBinaries(t *testing.T) {
	const slotKey = "Read([]u8->int,error,)#0"
	pkgP := &goir.RawSummary{
		PkgPath: "example.com/p",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/p.ReadAll",
				DirectCalls:    []string{"example.com/p.helper"},
				IfaceCallSlots: []string{slotKey},
			},
			{
				Sym:            "example.com/p.helper",
				LocalSafepoint: false,
			},
		},
	}

	var salt [32]byte
	salt[0] = 0x42

	factsATest := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySafepoint: true},
			"example.com/p.helper":  {reachable: true, noNormalSafepoint: true},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey: {monoTarget: "(*example.com/a.A).Read"},
		},
	}

	// a2.test has an extra unrelated implementation for a different interface,
	// leaving every closed-world assumption consumed by `p` identical.
	factsA2Test := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySafepoint: true},
			"example.com/p.helper":  {reachable: true, noNormalSafepoint: true},
			"example.com/other.Foo": {reachable: true},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey:         {monoTarget: "(*example.com/a.A).Read"},
			"Unrelated()#0": {monoTarget: "(*example.com/other.X).Unrelated"},
		},
	}

	// b.test introduces implementation B for the SAME interface slot invoked by `p`.
	factsBTest := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySafepoint: true},
			"example.com/p.helper":  {reachable: true, noNormalSafepoint: true},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey: {
				hasBi:     true,
				biTargets: [2]string{"(*example.com/a.A).Read", "(*example.com/b.B).Read"},
			},
		},
	}

	// Same assumptions + HasCCallback flipped must also invalidate p's Stage 4-7 cache.
	factsWithCCallback := &ProgramFacts{
		funcs:        factsATest.funcs,
		ifaceSlots:   factsATest.ifaceSlots,
		hasCCallback: true,
	}

	hashA := factsATest.ComputeSliceHash(pkgP, salt)
	hashA2 := factsA2Test.ComputeSliceHash(pkgP, salt)
	hashB := factsBTest.ComputeSliceHash(pkgP, salt)
	hashCB := factsWithCCallback.ComputeSliceHash(pkgP, salt)

	if hashA != hashA2 {
		t.Fatalf("expected identical SliceHash when unrelated program facts change:\n  a.test  = %x\n  a2.test = %x", hashA, hashA2)
	}
	if hashA == hashB {
		t.Fatalf("expected different SliceHash when b.test adds implementation B for p's interface slot (%x)", hashA)
	}
	if hashA == hashCB {
		t.Fatalf("expected different SliceHash when whole-program HasCCallback flips (%x)", hashA)
	}
}

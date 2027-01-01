package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestPkgInternalFactsAndSliceHash(t *testing.T) {
	salt := sha256.Sum256([]byte("pkg-internal-salt"))

	mkSummaries := func(crossPkgRefToHelper bool) []*goir.RawSummary {
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"main.helper", "main.asmTarget", "main.inlineable", "example.com/dep.Entry"},
				},
				{Sym: "main.helper"},
				{Sym: "main.asmTarget"},
				{
					Sym:             "main.inlineable",
					InlineCandidate: true,
					InlineBodyHash:  sha256.Sum256([]byte("main.inlineable")),
					DirectCalls:     []string{"main.helperFromInline"},
				},
				{Sym: "main.helperFromInline"},
			},
			Reach: &goir.ReachSummary{
				Imports: []string{"example.com/dep"},
				AsmRefs: []string{"main.asmTarget"},
			},
		}
		depCalls := []string{"example.com/dep.priv"}
		if crossPkgRefToHelper {
			depCalls = append(depCalls, "main.helper")
		}
		depSum := &goir.RawSummary{
			PkgPath: "example.com/dep",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/dep.Entry", DirectCalls: depCalls},
				{Sym: "example.com/dep.priv"},
			},
			Reach: &goir.ReachSummary{},
		}
		return []*goir.RawSummary{mainSum, depSum}
	}

	facts1 := Analyze(mkSummaries(false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !facts1.Func("main.helper").PkgInternal() || !facts1.Func("example.com/dep.priv").PkgInternal() {
		t.Fatal("package-local helpers must be marked PkgInternal")
	}
	for _, sym := range []string{"main.main", "main.asmTarget", "main.inlineable", "main.helperFromInline", "example.com/dep.Entry"} {
		if facts1.Func(sym).PkgInternal() {
			t.Fatalf("%s must not be marked PkgInternal", sym)
		}
	}

	// Binary codec round-trip must preserve PkgInternal.
	raw, err := facts1.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	dec, err := UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if !dec.Func("main.helper").PkgInternal() || dec.Func("example.com/dep.Entry").PkgInternal() {
		t.Fatalf("PkgInternal lost across binary round-trip: helper=%v entry=%v",
			dec.Func("main.helper").PkgInternal(), dec.Func("example.com/dep.Entry").PkgInternal())
	}

	// Cross-package linkname reference flips PkgInternal and invalidates SliceHash.
	facts2 := Analyze(mkSummaries(true), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if facts2.Func("main.helper").PkgInternal() {
		t.Fatal("main.helper referenced from another package must not be PkgInternal")
	}
	if facts1.SliceHash("main") == facts2.SliceHash("main") {
		t.Fatal("SliceHash(main) must invalidate when main.helper loses PkgInternal")
	}
}

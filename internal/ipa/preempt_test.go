package ipa_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestLoopPreemptIPAAndCodecRoundTrip(t *testing.T) {
	salt := sha256.Sum256([]byte("test-salt"))
	makeSummaries := func(rtInit goir.RuntimeInitFlags) []*goir.RawSummary {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.Spin", HasLoop: true, SuppressLoopPreempt: true},
			},
			Reach: &goir.ReachSummary{InitPure: true},
		}
		userSum := &goir.RawSummary{
			PkgPath: "example.com/user",
			Funcs: []goir.FuncSummary{
				{
					Sym:         "example.com/user.Loop",
					HasLoop:     true,
					DirectCalls: []string{"runtime.Spin"},
				},
				{
					Sym:                 "example.com/user.NoSplitLoop",
					HasLoop:             true,
					SuppressLoopPreempt: true,
					InlineCandidate:     true,
					InlineCost:          5,
					InlineBodyHash:      sha256.Sum256([]byte("nosplit-loop")),
				},
				{
					Sym:             "example.com/user.NoSuspendLoop",
					HasLoop:         true,
					LoopsNoSuspend:  true,
					InlineCandidate: true,
					InlineCost:      6,
					InlineBodyHash:  sha256.Sum256([]byte("nosuspend-loop")),
				},
			},
			Reach: &goir.ReachSummary{InitPure: true},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"example.com/user.Loop", "example.com/user.NoSplitLoop", "example.com/user.NoSuspendLoop"},
					ReachUses:   goir.ReachUses{RuntimeInit: rtInit},
				},
			},
			Reach: &goir.ReachSummary{
				Imports:  []string{"example.com/user"},
				InitPure: true,
			},
		}
		return []*goir.RawSummary{rtSum, userSum, mainSum}
	}

	// 1. PlanKey changes when EnableLoopPreempt toggles.
	deps := map[string][32]byte{"example.com/user": sha256.Sum256([]byte("u"))}
	entry := sha256.Sum256([]byte("m"))
	kOff := ipa.PlanKey(deps, entry, ipa.PlanOptions{EntryID: "main", EnableLoopPreempt: false, BuildConfigSalt: salt})
	kOn := ipa.PlanKey(deps, entry, ipa.PlanOptions{EntryID: "main", EnableLoopPreempt: true, BuildConfigSalt: salt})
	if kOff == kOn {
		t.Fatal("PlanKey must distinguish EnableLoopPreempt=false vs true")
	}

	// 2. Without UsesGoSpawn (even with channel-only UsesConcurrency), EnableLoopPreempt=true stays inactive.
	factsSingle := ipa.Analyze(makeSummaries(goir.UsesConcurrency), ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if factsSingle.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == false without concurrency")
	}
	if factsSingle.Func("example.com/user.Loop").MaySuspend() {
		t.Fatal("user.Loop must not be MaySuspend when LoopPreemptActive == false")
	}

	// 3. With UsesGoSpawn, EnableLoopPreempt=true activates loop preemption on user.Loop
	//    and propagates MaySuspend to main.main, while keeping runtime.Spin and NoSplitLoop non-suspending.
	sumsConc := makeSummaries(goir.UsesConcurrency | goir.UsesGoSpawn)
	factsConc := ipa.Analyze(sumsConc, ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if !factsConc.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true with concurrency")
	}
	if !factsConc.Func("example.com/user.Loop").MaySuspend() {
		t.Fatal("expected user.Loop MaySuspend == true")
	}
	if !factsConc.Func("main.main").MaySuspend() {
		t.Fatal("expected main.main MaySuspend == true via user.Loop")
	}
	if factsConc.Func("runtime.Spin").MaySuspend() {
		t.Fatal("runtime.Spin must stay MaySuspend == false")
	}
	if factsConc.Func("example.com/user.NoSplitLoop").MaySuspend() {
		t.Fatal("NoSplitLoop (SuppressLoopPreempt) must stay MaySuspend == false")
	}
	noSuspFF := factsConc.Func("example.com/user.NoSuspendLoop")
	if noSuspFF.MaySuspend() {
		t.Fatal("NoSuspendLoop (LoopsNoSuspend) must stay MaySuspend == false")
	}
	if !noSuspFF.MaySafepoint() {
		t.Fatal("NoSuspendLoop (LoopsNoSuspend) must keep MaySafepoint == true for GC STW soundness")
	}

	// 4. SliceHash for example.com/user must differ between inactive and active loop preemption.
	if factsSingle.SliceHash("example.com/user") == factsConc.SliceHash("example.com/user") {
		t.Fatal("SliceHash must invalidate when LoopPreemptActive changes")
	}

	// 5. Binary codec round-trip preserves LoopPreemptActive and SuppressLoopPreempt on inline summaries.
	raw, err := factsConc.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	dec, err := ipa.UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if !dec.LoopPreemptActive() {
		t.Fatal("decoded ProgramFacts lost LoopPreemptActive == true")
	}
	inl, ok := dec.InlineCandidate("example.com/user.NoSplitLoop")
	if !ok || !inl.SuppressLoopPreempt {
		t.Fatalf("decoded InlineCandidate lost SuppressLoopPreempt: ok=%v fs=%+v", ok, inl)
	}
	inlNS, ok := dec.InlineCandidate("example.com/user.NoSuspendLoop")
	if !ok || !inlNS.LoopsNoSuspend {
		t.Fatalf("decoded InlineCandidate lost LoopsNoSuspend: ok=%v fs=%+v", ok, inlNS)
	}
	if dec.ComputeSliceHash(sumsConc[1], salt) != factsConc.SliceHash("example.com/user") {
		t.Fatal("decoded SliceHash mismatch")
	}
}
